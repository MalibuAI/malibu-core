#!/usr/bin/env python3
"""Check a deployed app_compose.json against reviewed repo state; print compose_hash.

Usage: from a clean checkout of the origin/main TIP (trusted code), never from
a checkout of the deployed commit:

    git fetch origin && git checkout --detach origin/main
    python3 deploy/tee/verify_app_compose.py app_compose.json --commit <deployed commit>
    python3 deploy/tee/verify_app_compose.py app_compose.json          # find candidate commits

app_compose.json is `tcb_info.app_compose` from the dstack guest agent (port
8090), saved byte for byte. compose_hash = sha256 of exactly those bytes.

Trust order: everything here runs from the trusted checkout. The deployed
commit X is only read as git objects (`git --no-replace-objects`), and no file
of X is executed until X is proven to be reviewed main code.

It reports a match only if all of these hold, in this order:

1. Trusted checkout: this checkout's HEAD is on the first-parent chain of
   <base-ref> (after `git fetch`), it is clean for the deployment paths and
   has no assume-unchanged / skip-worktree entries there; `origin` is the
   GitHub repository --repo (default MalibuAI/malibu-core).
   --target (staging, the default, or prod) selects the compose file every
   step below reads: deploy/tee/docker-compose.staging.yaml or
   deploy/tee/docker-compose.prod.yaml (with phala.toml / phala.prod.toml).
2. X is on the FIRST-PARENT chain of <base-ref> (itself a squash/merge result
   on main, not a side-branch, PR-branch or unmerged commit), and (via `gh
   api`) a push-to-main run of .github/workflows/ci.yml has a successful
   `ci-required` job for X and for the commit that last changed the compose
   file before X (the pins proof). `--skip-ci-check` drops the CI part with a
   loud warning. It prints X, the pinned source and how far main is ahead.
3. Only then: X's deployment files are exported from the raw git blobs
   (regular files only; a .gitattributes content attribute on them is
   refused) to a temp dir; X's own `scripts/check_tee_compose.py --require-pinned` runs there
   (reviewed code of X; needs PyYAML), and the trusted image_inputs.py checks
   that the pinned image-source-commit is on main's first-parent chain and
   that its inputs hash to the pinned image-inputs-id. For --target prod the
   trusted code also requires the prod compose file's image pins (source
   commit, inputs id, gateway and tee-router digests, ZDR proof) to equal the
   staging compose file's at X, the pins that build-images.sh reproduces.
4. The whole document matches X's exported files (trusted logic below):
   * strict JSON: UTF-8, no duplicate keys at any level, no raw CR;
   * key set: every key known, the keys this deployment sets present;
   * docker_compose_file / pre_launch_script equal the repo files byte for
     byte; allowed_envs equals the compose file's `${NAME:?...}` names plus
     its `${NAME:-}` names, which may only be OPTIONAL_ENVS;
     port_policy equals phala.toml, with exact JSON types;
   * every launch setting pinned (PINNED, PINNED_IF_PRESENT, OPTIONAL_ONE_OF,
     requirements) and the forbidden keys absent or empty;
   * key_provider_id present and equal to X's deploy/tee/kms-key-provider-id.txt
     (the reviewed KMS public key; kms_enabled is pinned true);
   * the remaining platform metadata (name, salt, env_pubkey, version,
     default_gateway_domain) has exact type str and is printed.
"""

from __future__ import annotations

import sys

sys.dont_write_bytecode = True  # never leave or rely on .pyc files next to trusted code

import argparse  # noqa: E402
import hashlib  # noqa: E402
import json  # noqa: E402
import os  # noqa: E402
import re  # noqa: E402
import subprocess  # noqa: E402
import stat  # noqa: E402
import tempfile  # noqa: E402
import tomllib  # noqa: E402
import types  # noqa: E402
from pathlib import Path  # noqa: E402
from typing import Any, Callable  # noqa: E402

DEPLOY_DIR = Path(__file__).resolve().parent
REPO_ROOT = DEPLOY_DIR.parent.parent
CI_WORKFLOW = ".github/workflows/ci.yml"
# Paths whose working-tree state must equal HEAD before the comparison.
PROVENANCE_PATHS = ["deploy/tee", "scripts/check_tee_compose.py", "security/confinement"]

# Required, exact value and exact type.
PINNED: dict[str, Any] = {
    "runner": "docker-compose",
    "public_logs": False,
    "public_sysinfo": False,
    "public_tcbinfo": True,
    "kms_enabled": True,
    "secure_time": True,
}
# Required, one of these values (exact type). dstack 0.6.7 writes the JSON
# string "3"; earlier releases wrote the number 2.
REQUIRED_ONE_OF: dict[str, list[Any]] = {
    "manifest_version": [2, "3"],
}
REQUIRED = (
    set(PINNED)
    | set(REQUIRED_ONE_OF)
    | {"docker_compose_file", "pre_launch_script", "allowed_envs", "port_policy", "key_provider_id"}
)
# Optional; when present, exactly this value and type.
PINNED_IF_PRESENT: dict[str, Any] = {
    "key_provider": "kms",
    "local_key_provider_enabled": False,
    "no_instance_id": False,
    "gateway_enabled": True,
    "tproxy_enabled": True,
}
# Optional; when present, one of these values (exact type; None means JSON null).
OPTIONAL_ONE_OF: dict[str, list[Any]] = {
    "swap_size": [None, 0, "0"],
    "snapshotter": [None, "overlayfs"],
    "storage_fs": ["ext4", "zfs"],
    "event_log_version": [None, 1, 2],
    "storage_discard": [None, False],
}
# key_provider_id identifies the KMS that releases the app keys (dstack 0.6.7
# writes the KMS public key as hex SPKI DER). Required, and exactly the
# reviewed value in KMS_PIN_FILE (lowercase hex of whole bytes, at most
# KEY_PROVIDER_ID_MAX_BYTES, one line): kms_enabled is pinned true, so every
# accepted document names the reviewed KMS. The pin file is read from the deployed
# commit's exported files, like phala.toml; it is not an image input.
KMS_PIN_FILE = "kms-key-provider-id.txt"
KEY_PROVIDER_ID_MAX_BYTES = 512
KEY_PROVIDER_ID_RE = re.compile(r"(?:[0-9a-f]{2}){1,%d}\Z" % KEY_PROVIDER_ID_MAX_BYTES)
FEATURES = {"kms", "tproxy-net"}
# requirements: absent, null, or an object with only these keys and values.
REQUIREMENTS_ONE_OF: dict[str, list[Any]] = {
    "tdx_measure_acpi_tables": [None, True],
    "health_check": [None, True, False],
}
FORBIDDEN = {"bash_script", "init_script", "docker_config", "verity_volumes"}
METADATA = {"name", "salt", "env_pubkey", "version", "default_gateway_domain"}
KNOWN_KEYS = (
    REQUIRED
    | set(PINNED_IF_PRESENT)
    | set(OPTIONAL_ONE_OF)
    | FORBIDDEN
    | METADATA
    | {"features", "requirements"}
)


class DuplicateKey(ValueError):
    pass


def _no_duplicates(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    out: dict[str, Any] = {}
    for key, value in pairs:
        if key in out:
            raise DuplicateKey(key)
        out[key] = value
    return out


def _same(a: Any, b: Any) -> bool:
    """Equal with exact JSON types (True is not 1, 0 is not False)."""
    return type(a) is type(b) and a == b


def _one_of(value: Any, allowed: list[Any]) -> bool:
    return any(_same(value, a) for a in allowed)


# The only `${NAME:-}` references (empty default) the compose file may hold:
# the optional one-time gateway.db import of the db-import service
# (deploy/tee/DB-IMPORT.md), the gateway's optional payout-route
# credential (empty: the gateway sends the service token there), and the
# gateway's relay video bases and buyer reference secret (empty: no reference
# is sent and relay start frames are refused). Every other reference is
# `${NAME:?...}`.
OPTIONAL_ENVS = frozenset({
    "DB_IMPORT_URL", "DB_IMPORT_KEY", "DB_IMPORT_SHA256", "COORDINATOR_PAYOUT_TOKEN",
    "MALIBU_RELAY_BASE_URLS", "MALIBU_RELAY_BUYER_REF_SECRET",
})
# `$${...}` is an escaped dollar (the config-init script), not a reference.
REQUIRED_ENV_REF_RE = re.compile(r"(?<!\$)\$\{([A-Z][A-Z0-9_]*):\?")
OPTIONAL_ENV_REF_RE = re.compile(r"(?<!\$)\$\{([A-Z][A-Z0-9_]*):-\}")


def optional_env_refs(compose_text: str) -> set[str]:
    return set(OPTIONAL_ENV_REF_RE.findall(compose_text))


def expected_allowed_envs(compose_text: str) -> set[str]:
    """The `${NAME:?...}` names plus the `${NAME:-}` names that are OPTIONAL_ENVS
    (verify() refuses a compose file with any other `${NAME:-}`)."""
    required = set(REQUIRED_ENV_REF_RE.findall(compose_text))
    return required | (optional_env_refs(compose_text) & OPTIONAL_ENVS)


def _ports(policy: Any) -> Any:
    if not isinstance(policy, dict) or type(policy.get("ports")) is not list:
        return None
    out = []
    for entry in policy["ports"]:
        if type(entry) is not dict or set(entry) - {"port", "pp"} or "port" not in entry:
            return None
        if type(entry["port"]) is not int or ("pp" in entry and type(entry["pp"]) is not bool):
            return None
        out.append((entry["port"], entry.get("pp", False)))
    return sorted(out)


def read_kms_pin(deploy_dir: Path) -> tuple[str | None, str]:
    """(pinned key_provider_id, error). The file must be a regular file holding
    one line of lowercase hex; anything else is an error (no pin)."""
    path = deploy_dir / KMS_PIN_FILE
    name = f"deploy/tee/{KMS_PIN_FILE}"
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    except OSError as exc:
        return None, f"{name} is required (the reviewed KMS key_provider_id): {exc.strerror}"
    try:
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            return None, f"{name} must be a regular file"
        data = os.read(fd, 2 * KEY_PROVIDER_ID_MAX_BYTES + 2)
    finally:
        os.close(fd)
    if not data.endswith(b"\n") or not KEY_PROVIDER_ID_RE.match(data[:-1].decode("ascii", "replace")):
        return None, f"{name} must be one line of lowercase hex (at most {KEY_PROVIDER_ID_MAX_BYTES} bytes)"
    return data[:-1].decode("ascii"), ""


def _target_files(target: str) -> tuple[str, str]:
    """(compose file, phala file) names under deploy/tee/ for a deployment target."""
    if target == "prod":
        return "docker-compose.prod.yaml", "phala.prod.toml"
    if target == "standby":
        return "docker-compose.standby.yaml", "phala.standby.toml"
    if target == "staging":
        return "docker-compose.staging.yaml", "phala.toml"
    raise ValueError(f"unknown target {target!r} (expected one of staging, prod, standby)")


def compose_path(target: str) -> str:
    """Repo path of the target's compose file."""
    return f"deploy/tee/{_target_files(target)[0]}"


# The image pins a prod compose file must share with the staging compose file
# of the same commit (image_inputs.read_pins fields).
PROD_PIN_PARITY_FIELDS = ("state", "image-source-commit", "image-inputs-id", "gateway", "tee-router", "proof")
# Attested-upstream prod (SPEC-054-R010, deploy/tee/README.md "Attested
# upstream"): tee-router runs a privately built image, so its digest and ZDR
# proof are not staging's; the gateway pins still are, and the public build is
# described by the gateway's single source / inputs line.
ATTESTED_PIN_PARITY_FIELDS = ("state", "gateway")
ATTESTED_IMAGE_LINE_RE = re.compile(
    r"^    image: ghcr\.io/malibuai/malibu-core-tee-router-attested@sha256:([0-9a-f]{64})$", re.M
)
ATTESTED_COMMIT_RE = re.compile(r"^    # attested-(core|overlay)-commit: ([0-9a-f]{40})$", re.M)
# The whole tee-router service head, captured together (core, overlay, digest).
ATTESTED_BLOCK_RE = re.compile(
    r"^  tee-router:\n"
    r"    # attested-core-commit: ([0-9a-f]{40})\n"
    r"    # attested-overlay-commit: ([0-9a-f]{40})\n"
    r"    image: ghcr\.io/malibuai/malibu-core-tee-router-attested@sha256:([0-9a-f]{64})\n",
    re.M,
)
ATTESTED_UNIQUE_STRINGS = ("malibu-core-tee-router-attested", "attested-core-commit", "attested-overlay-commit")
# A file the reviewed core commit must contain: the attested-upstream interface.
ATTESTED_CORE_MARKER_PATH = "gateway/internal/attestedupstream/policy.go"
# Encrypted env names the registry-login pre-launch script reads; allowed only
# with that script (check_tee_compose.py allows it only for attested prod).
REGISTRY_ENVS = frozenset({"DSTACK_DOCKER_REGISTRY", "DSTACK_DOCKER_USERNAME", "DSTACK_DOCKER_PASSWORD"})
REGISTRY_LOGIN_MARKER = 'docker login --username "$DSTACK_DOCKER_USERNAME" --password-stdin ghcr.io'
# Peer replication seeds must be derived via peer-key-init into a tmpfs file,
# never passed through TEE env vars or allowed_envs.
FORBIDDEN_PEER_SEED_ENVS = frozenset({
    "MACPROVIDER_GATEWAY_PEER_KEY_SEED",
    "MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS",
})
STANDBY_PIN_PARITY_FIELDS = ("state", "gateway")


def is_attested(compose_text: str) -> bool:
    """Whether a compose file pins the attested tee-router image."""
    return bool(ATTESTED_IMAGE_LINE_RE.search(compose_text))


def attested_commits(compose_text: str) -> dict[str, list[str]]:
    found: dict[str, list[str]] = {"core": [], "overlay": []}
    for kind, sha in ATTESTED_COMMIT_RE.findall(compose_text):
        found[kind].append(sha)
    return found


def hidden_text_errors(compose_text: str) -> list[str]:
    """Text forms that make parsed values differ from the lines these checks
    read: YAML hex escapes, escaped line breaks joining a name, and extra
    documents (Compose merges a second `---` document)."""
    errors: list[str] = []
    if re.search(r"\\[xuU]", compose_text):
        errors.append("docker-compose.prod.yaml (attested): no \\x, \\u or \\U escapes")
    if re.search(r"^(---|\.\.\.)", compose_text, re.M):
        errors.append("docker-compose.prod.yaml (attested): a single YAML document only (no --- or ...)")
    if "DSTACK_DOCKER_" in re.sub(r"\\\n[ \t]*", "", compose_text):
        errors.append("docker-compose.prod.yaml (attested): DSTACK_DOCKER_* must not reach any service")
    return errors


def _services_section(compose_text: str) -> str:
    """The text of the top-level `services:` mapping (up to the next top-level key)."""
    m = re.search(r"^services:\n(.*?)(?=^[^\s#]|\Z)", compose_text, re.M | re.S)
    return m.group(0) if m else ""


def attested_block(compose_text: str) -> tuple[list[str], tuple[str, str, str] | None]:
    """(errors, (core, overlay, digest)) for an attested prod file (trusted check).

    The block must be the tee-router service head inside `services:`, and each
    attested marker string must occur exactly once in the file, so no copy
    elsewhere (a template, a comment) can carry the commits or digest."""
    errors: list[str] = []
    for marker in ATTESTED_UNIQUE_STRINGS:
        if compose_text.count(marker) != 1:
            errors.append(f"docker-compose.prod.yaml (attested): {marker!r} must appear exactly once")
    blocks = ATTESTED_BLOCK_RE.findall(_services_section(compose_text))
    if len(blocks) != 1:
        errors.append("docker-compose.prod.yaml (attested): services.tee-router must start with the "
                      "attested-core-commit, attested-overlay-commit and attested image lines")
        return errors, None
    return errors, blocks[0]


def prod_pin_parity(prod_text: str, staging_text: str) -> list[str]:
    """Errors unless the prod compose file carries exactly the staging pins (trusted check)."""
    read_pins = _trusted_image_inputs().read_pins
    prod, staging = read_pins(prod_text), read_pins(staging_text)
    if not is_attested(prod_text):
        return [f"docker-compose.prod.yaml: {field} pins {prod[field]} differ from docker-compose.staging.yaml {staging[field]}"
                for field in PROD_PIN_PARITY_FIELDS if prod[field] != staging[field]]
    errors = [f"docker-compose.prod.yaml: {field} pins {prod[field]} differ from docker-compose.staging.yaml {staging[field]}"
              for field in ATTESTED_PIN_PARITY_FIELDS if prod[field] != staging[field]]
    for field in ("image-source-commit", "image-inputs-id"):
        if len(prod[field]) != 1 or set(prod[field]) != set(staging[field]):
            errors.append(f"docker-compose.prod.yaml (attested): {field} must be one line equal to "
                          f"docker-compose.staging.yaml's, found {prod[field]} vs {staging[field]}")
    if prod["tee-router"]:
        errors.append("docker-compose.prod.yaml (attested): the public tee-router image must not be pinned too")
    block_errors, block = attested_block(prod_text)
    errors += block_errors
    if block and prod["image-source-commit"] != [block[0]]:
        errors.append("docker-compose.prod.yaml (attested): attested-core-commit must equal the gateway "
                      f"image-source-commit, found {block[0]} vs {prod['image-source-commit']}")
    errors += hidden_text_errors(prod_text)
    return errors


def standby_pin_parity(standby_text: str, staging_text: str) -> list[str]:
    """Errors unless the standby compose file carries the staging gateway pins (trusted check)."""
    read_pins = _trusted_image_inputs().read_pins
    standby, staging = read_pins(standby_text), read_pins(staging_text)
    errors = [
        f"docker-compose.standby.yaml: {field} pins {standby[field]} differ from docker-compose.staging.yaml {staging[field]}"
        for field in STANDBY_PIN_PARITY_FIELDS
        if standby[field] != staging[field]
    ]
    for field in ("image-source-commit", "image-inputs-id"):
        if len(standby[field]) != 1 or set(standby[field]) != set(staging[field]):
            errors.append(
                f"docker-compose.standby.yaml: {field} must be one line equal to "
                f"docker-compose.staging.yaml's, found {standby[field]} vs {staging[field]}"
            )
    return errors


def verify(raw: bytes, deploy_dir: Path = DEPLOY_DIR, target: str = "staging") -> tuple[list[str], dict[str, Any]]:
    """Return (errors, metadata values). Pure: no git, no subprocess."""
    if b"\r" in raw:
        return ["app_compose.json contains a raw CR byte"], {}
    try:
        doc = json.loads(raw.decode("utf-8"), object_pairs_hook=_no_duplicates)
    except DuplicateKey as exc:
        return [f"app_compose.json has a duplicate key {exc.args[0]!r}"], {}
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        return [f"app_compose.json is not UTF-8 JSON: {exc}"], {}
    if type(doc) is not dict:
        return ["app_compose.json must be a JSON object"], {}
    errors: list[str] = []
    compose_name, phala_name = _target_files(target)
    compose_text = (deploy_dir / compose_name).read_bytes().decode("utf-8")
    prelaunch = (deploy_dir / "pre-launch.sh").read_bytes().decode("utf-8")
    phala = tomllib.loads((deploy_dir / phala_name).read_bytes().decode("utf-8"))

    for key in sorted(set(doc) - KNOWN_KEYS):
        errors.append(f"unknown key {key!r}")
    for key in sorted(REQUIRED - set(doc)):
        errors.append(f"missing key {key!r}")

    for key, want in (("docker_compose_file", compose_text), ("pre_launch_script", prelaunch)):
        if not _same(doc.get(key), want):
            errors.append(f"{key} differs from the repo file (byte comparison)")
        elif "\r" in doc[key]:
            errors.append(f"{key} contains CR")
        elif re.search(r"[^\x20-\x7e\n]", doc[key]):
            errors.append(f"{key} contains a character other than printable ASCII and newline")
    envs = doc.get("allowed_envs")
    want_envs = expected_allowed_envs(compose_text)
    if (target == "prod" and is_attested(compose_text) and REGISTRY_LOGIN_MARKER in prelaunch
            and not hidden_text_errors(compose_text) and type(envs) is list
            and REGISTRY_ENVS <= {e for e in envs if type(e) is str}):
        # The registry-login pre-launch script reads exactly these three.
        want_envs = want_envs | REGISTRY_ENVS
    stray = optional_env_refs(compose_text) - OPTIONAL_ENVS
    if stray:
        errors.append(f"{compose_name}: `${{NAME:-}}` is only allowed for {sorted(OPTIONAL_ENVS)}, found {sorted(stray)}")
    # Refuse escapes, line-continuation joins, and multi-document YAML across all targets.
    for h_err in hidden_text_errors(compose_text):
        errors.append(h_err.replace("docker-compose.prod.yaml (attested)", compose_name))
    joined_compose = re.sub(r"\\\n[ \t]*", "", compose_text)
    for bad in sorted(FORBIDDEN_PEER_SEED_ENVS):
        if re.search(rf"\b{re.escape(bad)}\b", joined_compose):
            errors.append(f"{compose_name}: {bad} is forbidden in TEE compose (use peer-key-init and _FILE)")
        if type(envs) is list and bad in envs:
            errors.append(f"allowed_envs: {bad} is forbidden in TEE deployments (use peer-key-init and _FILE)")
    if (
        type(envs) is not list
        or any(type(e) is not str for e in envs)
        or len(envs) != len(set(envs))
        or set(envs) != want_envs
    ):
        got = {e for e in envs if type(e) is str} if type(envs) is list else set()
        errors.append(f"allowed_envs must be exactly {sorted(want_envs)} (strings, no duplicates); differs by {sorted(got ^ want_envs)}")
        missing_optional = sorted((want_envs - got) & OPTIONAL_ENVS)
        if missing_optional:
            errors.append(
                f"allowed_envs lacks the optional names {missing_optional}: keep DB_IMPORT_URL, "
                "DB_IMPORT_KEY, DB_IMPORT_SHA256, COORDINATOR_PAYOUT_TOKEN, MALIBU_RELAY_BASE_URLS and "
                "MALIBU_RELAY_BUYER_REF_SECRET in the encrypted env file "
                "(EMPTY values when unused; blank the import values after an import, do not remove "
                "them); see deploy/tee/README.md"
            )
    policy, want_policy = doc.get("port_policy"), phala.get("port_policy", {})
    if (
        type(policy) is not dict
        or set(policy) != {"restrict_mode", "ports"}
        or not _same(policy.get("restrict_mode"), want_policy.get("restrict_mode"))
        or _ports(policy) is None
        or _ports(policy) != _ports(want_policy)
    ):
        errors.append(f"port_policy must equal phala.toml [port_policy] with exact types, got {policy!r}")

    for key, want in PINNED.items():
        if key in doc and not _same(doc[key], want):
            errors.append(f"{key} must be {want!r}, got {doc[key]!r}")
    for key in ("public_logs", "public_sysinfo", "public_tcbinfo", "secure_time"):
        if not _same(PINNED[key], phala.get(key)):
            errors.append(f"verifier pin {key}={PINNED[key]!r} disagrees with phala.toml")
    for key, want in PINNED_IF_PRESENT.items():
        if key in doc and not _same(doc[key], want):
            errors.append(f"{key} must be {want!r} when present, got {doc[key]!r}")
    if "gateway_enabled" not in doc and "tproxy_enabled" not in doc:
        errors.append("gateway_enabled (or legacy tproxy_enabled) must be present and true")
    for key, allowed in REQUIRED_ONE_OF.items():
        if key in doc and not _one_of(doc[key], allowed):
            errors.append(f"{key} must be one of {allowed!r}, got {doc[key]!r}")
    for key, allowed in OPTIONAL_ONE_OF.items():
        if key in doc and not _one_of(doc[key], allowed):
            errors.append(f"{key} must be absent or one of {allowed!r}, got {doc[key]!r}")
    kp_pin, kp_pin_error = read_kms_pin(deploy_dir)
    if kp_pin_error:
        errors.append(kp_pin_error)
    kp_id = doc.get("key_provider_id")
    if "key_provider_id" not in doc:
        pass  # reported as a missing required key
    elif type(kp_id) is not str or not KEY_PROVIDER_ID_RE.match(kp_id):
        errors.append(
            f"key_provider_id must be lowercase hex of at most {KEY_PROVIDER_ID_MAX_BYTES} bytes "
            f"equal to deploy/tee/{KMS_PIN_FILE}, got {kp_id!r}"
        )
    elif kp_pin is not None and kp_id != kp_pin:
        errors.append(f"key_provider_id differs from deploy/tee/{KMS_PIN_FILE}, got {kp_id!r}")
    if "features" in doc:
        feats = doc["features"]
        if type(feats) is not list or any(type(f) is not str for f in feats) or not set(feats) <= FEATURES:
            errors.append(f"features must be a list of strings from {sorted(FEATURES)}, got {feats!r}")
    if "requirements" in doc and doc["requirements"] is not None:
        req = doc["requirements"]
        if type(req) is not dict:
            errors.append(f"requirements must be absent, null or an object, got {req!r}")
        else:
            for key in sorted(set(req) - set(REQUIREMENTS_ONE_OF)):
                errors.append(f"requirements.{key} is not allowed")
            for key, allowed in REQUIREMENTS_ONE_OF.items():
                if key in req and not _one_of(req[key], allowed):
                    errors.append(f"requirements.{key} must be one of {allowed!r}, got {req[key]!r}")
    for key in sorted(FORBIDDEN & set(doc)):
        if doc[key] not in (None, "", []):
            errors.append(f"{key} must be absent or empty, got {doc[key]!r}")
    info: dict[str, Any] = {}
    for key in sorted(METADATA & set(doc)):
        if type(doc[key]) is not str and not (key == "salt" and doc[key] is None):
            errors.append(f"{key} must be a string, got {type(doc[key]).__name__}")
        info[key] = doc[key]
    if "key_provider_id" in doc:
        info["key_provider_id"] = kp_id
    return errors, info


GhApi = Callable[[str], Any]
DEFAULT_REPO = "MalibuAI/malibu-core"
COMPOSE_PATH = "deploy/tee/docker-compose.staging.yaml"
TARGETS = ("staging", "prod", "standby")
PRELAUNCH_PATH = "deploy/tee/pre-launch.sh"


def _run(cmd: list[str], repo: Path, extra_env: dict[str, str] | None = None,
         **kw: Any) -> subprocess.CompletedProcess[str]:
    if cmd and cmd[0] == "git":
        cmd = ["git", "--no-replace-objects", *cmd[1:]]
    env = {**os.environ, **(extra_env or {}), "GIT_NO_REPLACE_OBJECTS": "1"}
    return subprocess.run(cmd, cwd=repo, capture_output=True, text=True, check=False, env=env, **kw)


def _gh_api(path: str) -> Any:
    r = subprocess.run(["gh", "api", path], capture_output=True, text=True, check=False)
    if r.returncode != 0:
        raise RuntimeError(r.stderr.strip() or f"gh api {path} failed")
    return json.loads(r.stdout)


GITHUB_REMOTE_RE = re.compile(
    r"^(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)"
    r"([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?\Z"
)


def repo_slug(repo: Path, remote: str) -> str:
    url = _run(["git", "remote", "get-url", remote], repo).stdout.strip()
    m = GITHUB_REMOTE_RE.match(url)
    if not m:
        raise RuntimeError(f"remote {remote!r} is not a GitHub repository")
    return m.group(1)


def ci_required_passed(slug: str, sha: str, branch: str, gh: GhApi) -> bool:
    """True if a push-to-<branch> run of .github/workflows/ci.yml for `sha` has a
    successful `ci-required` job in its latest attempt. A run cancelled by a newer
    push counts once `ci-required` is re-run on it and passes."""
    runs = gh(f"repos/{slug}/actions/runs?head_sha={sha}&event=push&branch={branch}&per_page=100")
    for run in runs.get("workflow_runs", []):
        if (run.get("head_sha") != sha or run.get("event") != "push" or run.get("head_branch") != branch
                or run.get("path") != CI_WORKFLOW):
            continue
        jobs = gh(f"repos/{slug}/actions/runs/{run['id']}/jobs?filter=latest&per_page=100")
        if any(j.get("name") == "ci-required" and j.get("conclusion") == "success" for j in jobs.get("jobs", [])):
            return True
    return False


def first_parent_chain(repo: Path, base_ref: str) -> list[str]:
    r = _run(["git", "rev-list", "--first-parent", base_ref], repo)
    return r.stdout.split() if r.returncode == 0 else []


def hidden_entries(repo: Path) -> str:
    """assume-unchanged (lowercase tag) / skip-worktree (S) entries hide edits from `git status`."""
    out = _run(["git", "ls-files", "-v", "--", *PROVENANCE_PATHS], repo).stdout
    return "\n".join(line for line in out.splitlines() if line[:1].islower() or line.startswith("S "))


CONTENT_ATTRIBUTES = ("export-subst", "ident", "filter", "eol", "text")


def content_attributes(repo: Path, commit: str) -> list[str]:
    """Attributes of `commit`'s own .gitattributes that would rewrite the deployment paths."""
    names = _run(["git", "ls-tree", "-r", "-z", "--name-only", "--full-tree", commit, "--", *PROVENANCE_PATHS], repo)
    paths = [n for n in names.stdout.split("\0") if n]
    if not paths:
        return []
    r = _run(["git", "check-attr", "-z", "--source", commit, *CONTENT_ATTRIBUTES, "--", *paths], repo)
    if r.returncode != 0:
        return [f"git check-attr failed: {r.stderr.strip()}"]
    fields = r.stdout.split("\0")
    return [f"{fields[k]}: {fields[k + 1]}={fields[k + 2]}" for k in range(0, len(fields) - 2, 3)
            if fields[k + 2] != "unspecified"]


def export_commit(repo: Path, commit: str, dest: Path) -> None:
    """Write PROVENANCE_PATHS of `commit` under dest from the raw git blobs
    (trusted image_inputs.export: ls-tree + cat-file --batch, re-hashed, no
    replace refs, regular files only). No attribute or filter applies."""
    attrs = content_attributes(repo, commit)
    if attrs:
        raise RuntimeError(f"{commit}: .gitattributes sets content attributes on deployment paths: {attrs}")
    try:
        _trusted_image_inputs().export(repo, dest, commit, tuple(PROVENANCE_PATHS))
    except SystemExit as exc:
        raise RuntimeError(f"export of {commit} refused: {exc}") from None


def _trusted_image_inputs() -> Any:
    """The trusted checkout's image_inputs.py, compiled from its source bytes
    (never from a cached .pyc)."""
    path = DEPLOY_DIR / "image_inputs.py"
    module = types.ModuleType("trusted_image_inputs")
    module.__file__ = str(path)
    sys.modules["trusted_image_inputs"] = module
    exec(compile(path.read_bytes(), str(path), "exec"), module.__dict__)  # noqa: S102 (trusted checkout)
    return module


def default_pin_check(repo: Path, compose_text: str, base_ref: str) -> str:
    """The pinned source commit, checked by the TRUSTED image_inputs.py. Raises on failure."""
    try:
        return _trusted_image_inputs().pin_source(repo, compose_text, base_ref) or "unpinned"
    except SystemExit as exc:
        raise RuntimeError(str(exc)) from None


def provenance(
    repo: Path,
    base_ref: str,
    commit: str,
    export_dir: Path,
    fetch: bool = True,
    checker: list[str] | None = None,
    ci_check: bool = True,
    gh: GhApi | None = None,
    pin_check: Callable[[Path, str, str], str] | None = None,
    expected_repo: str = DEFAULT_REPO,
    target: str = "staging",
) -> tuple[list[str], list[str]]:
    """(errors, notes). On success X's deployment files are exported to export_dir.

    `target` selects the compose file whose history (pins proof), CI and image
    pins are checked: deploy/tee/docker-compose.staging.yaml or
    deploy/tee/docker-compose.prod.yaml."""
    notes: list[str] = []
    try:
        target_compose = compose_path(target)
    except ValueError as exc:
        return [str(exc)], notes
    remote, _, branch = base_ref.partition("/")
    if fetch:
        r = _run(["git", "fetch", "--quiet", remote, branch], repo)
        if r.returncode != 0:
            return [f"git fetch {remote} {branch} failed: {r.stderr.strip()}"], notes

    # 1. The checkout this code runs from must itself be reviewed main code.
    errors: list[str] = []
    chain = first_parent_chain(repo, base_ref)
    tip = _run(["git", "rev-parse", "HEAD"], repo).stdout.strip()
    if tip not in chain:
        errors.append(f"this checkout ({tip}) is not on the first-parent chain of {base_ref}: "
                      f"run the verifier from {base_ref}'s tip, never from the deployed commit")
    status = _run(["git", "status", "--porcelain", "--", *PROVENANCE_PATHS], repo)
    ignored = _run(["git", "status", "--porcelain", "--ignored", "--", *PROVENANCE_PATHS], repo).stdout.splitlines()
    python_files = [line for line in ignored if line.startswith("!! ") and re.search(r"(\.pyc?|__pycache__/?)$", line)]
    if python_files:
        errors.append(f"ignored Python files under {PROVENANCE_PATHS} (remove them, e.g. `git clean -fdX deploy/tee`): "
                      + ", ".join(line[3:] for line in python_files))
    if status.returncode != 0 or status.stdout.strip():
        errors.append(f"checkout is not clean for {PROVENANCE_PATHS}: {status.stdout.strip() or status.stderr.strip()}")
    hidden = hidden_entries(repo)
    if hidden:
        errors.append(f"assume-unchanged / skip-worktree entries under {PROVENANCE_PATHS}: {hidden}")
    try:
        slug = repo_slug(repo, remote)
        notes.append(f"repository: {slug}")
        if slug.lower() != expected_repo.lower():
            errors.append(f"{remote} is {slug}, expected {expected_repo} (pass --repo to verify another repository)")
    except RuntimeError as exc:
        errors.append(str(exc))
        slug = ""
    if errors:
        return errors, notes

    # 2. X must be reviewed main code before any of its files is used.
    r = _run(["git", "rev-parse", "--verify", "--quiet", f"{commit}^{{commit}}"], repo)
    sha = r.stdout.strip()
    if r.returncode != 0 or not re.fullmatch(r"[0-9a-f]{40}", sha):
        return [f"{commit!r} is not a commit here (fetch it?)"], notes
    if sha not in chain:
        return [f"deployed commit {sha} is not on the first-parent chain of {base_ref}: it was not itself "
                "merged (squash or merge commit) into the reviewed branch; nothing from it was run"], notes
    behind = _run(["git", "rev-list", "--count", f"{sha}..{base_ref}"], repo).stdout.strip()
    subject = _run(["git", "log", "-1", "--format=%cs %s", sha], repo).stdout.strip()
    notes.append(f"deployed commit: {sha} ({subject})")
    notes.append(f"{base_ref} is {behind} commit(s) ahead of it: check this is the intended release, not a rollback")
    notes.append(f"target: {target} ({target_compose})")

    def last_change(path: str) -> str:
        return _run(["git", "log", "--first-parent", "-1", "--format=%H", sha, "--", path], repo).stdout.strip()

    proofs = [("deployed commit", sha), ("last compose change (pins proof)", last_change(target_compose))]
    if target_compose != COMPOSE_PATH:
        # The prod pins must equal staging's (checked below), so staging's pins proof counts too.
        proofs.append(("last staging compose change (pins proof)", last_change(COMPOSE_PATH)))
    if ci_check:
        checked: set[str] = set()
        for label, c in proofs:
            if not c or c in checked:
                continue
            checked.add(c)
            try:
                if not ci_required_passed(slug, c, branch, gh or _gh_api):
                    errors.append(f"no successful `ci-required` job from a push to {branch} for the {label} {c}")
            except (RuntimeError, OSError, ValueError, KeyError) as exc:
                errors.append(f"cannot check CI for {c} ({exc}); install/authenticate `gh` or pass --skip-ci-check")
    else:
        notes.append("WARNING: --skip-ci-check: the `ci-required` results on the reviewed branch were NOT verified")
    if errors:
        return errors, notes

    # 3. Reviewed: export X's files and run X's checker; trusted pin check.
    try:
        export_commit(repo, sha, export_dir)
    except RuntimeError as exc:
        return [str(exc)], notes
    cmd = checker if checker is not None else [sys.executable, "-B", "-P", "scripts/check_tee_compose.py", "--require-pinned"]
    # The export has no git history; the checker reads pinned commits from this checkout.
    chk = _run(cmd, export_dir, extra_env={"CHECK_TEE_COMPOSE_GIT_REPO": str(repo.resolve())})
    if chk.returncode != 0:
        errors.append(f"{sha}: check_tee_compose.py --require-pinned failed: {(chk.stderr or chk.stdout).strip()}")
    try:
        compose_text = (export_dir / target_compose).read_text()
    except OSError as exc:
        return errors + [f"{sha}: {target_compose} is missing or unreadable: {exc.strerror or exc}"], notes
    if target_compose != COMPOSE_PATH:
        try:
            staging_text = (export_dir / COMPOSE_PATH).read_text()
            if target == "standby":
                errors += standby_pin_parity(compose_text, staging_text)
            else:
                errors += prod_pin_parity(compose_text, staging_text)
        except OSError as exc:
            errors.append(f"{sha}: {COMPOSE_PATH} is missing or unreadable: {exc.strerror or exc}")
    attested = target == "prod" and is_attested(compose_text)
    if attested:
        # The public pins live in the staging file (checked equal above);
        # the attested tee-router image is rebuilt from the private adapter.
        _, block = attested_block(compose_text)
        core, overlay, digest = block if block else ("", "?", "?")
        if not core or core not in chain:
            errors.append(f"attested-core-commit {core or '?'} is not on the first-parent chain of {base_ref}")
        elif _run(["git", "--no-replace-objects", "cat-file", "-e", f"{core}:{ATTESTED_CORE_MARKER_PATH}"],
                  repo).returncode != 0:
            errors.append(f"attested-core-commit {core} has no {ATTESTED_CORE_MARKER_PATH}: it predates the "
                          "attested-upstream tee-router")
        notes.append(
            f"attested tee-router: core {core or '?'}, overlay {overlay}, image sha256:{digest}. This image is NOT "
            "publicly reproducible: it is trusted on the private build, and anyone with read access to the private "
            "adapter repository can rebuild it with its build.sh and compare the digest. Its "
            "TEE_ROUTER_BINARY_ZDR_PROOF_SHA256 comes from that build too"
        )
        try:
            compose_text = (export_dir / COMPOSE_PATH).read_text()
        except OSError as exc:
            return errors + [f"{sha}: {COMPOSE_PATH} is missing or unreadable: {exc.strerror or exc}"], notes
    try:
        source = (pin_check or default_pin_check)(repo, compose_text, base_ref)
        ahead = _run(["git", "rev-list", "--count", f"{source}..{base_ref}"], repo).stdout.strip()
        notes.append(
            f"pinned image-source-commit: {source} ({base_ref} is {ahead or '?'} commit(s) ahead of it); "
            f"reproduce the pinned images from this trusted checkout with `DETERMINISM=1 bash "
            f"deploy/tee/build-images.sh pins --base {base_ref} --compose-from {sha}` (README step 3)"
            + (f" (it reads the staging compose file, whose pins the {target} file was checked to equal)"
               if target_compose != COMPOSE_PATH else "")
        )
        if attested:
            notes.append(f"REMINDER: the gateway GHCR package must be public "
                         f"(`bash deploy/tee/build-images.sh check-public --compose-from {sha}`); the attested "
                         "tee-router package must stay PRIVATE and is pulled with the DSTACK_DOCKER_* credentials")
        else:
            notes.append(f"REMINDER: both GHCR packages must be public (the CVM pulls without credentials): "
                         f"`bash deploy/tee/build-images.sh check-public --compose-from {sha}` must pass before deploying")
    except RuntimeError as exc:
        errors.append(f"pinned image-source-commit check failed: {exc}")
    return errors, notes


def find_commits(repo: Path, base_ref: str, raw: bytes, target: str = "staging") -> list[str]:
    """First-parent commits of base_ref whose compose file and pre-launch.sh equal the document's."""
    try:
        doc = json.loads(raw.decode("utf-8"))
        want = (doc["docker_compose_file"], doc["pre_launch_script"])
    except (ValueError, KeyError, TypeError, UnicodeDecodeError):
        return []
    compose_name, _ = _target_files(target)
    compose_path = f"deploy/tee/{compose_name}"
    changes = _run(["git", "log", "--first-parent", "--format=%H", base_ref, "--", compose_path, PRELAUNCH_PATH], repo)
    found = []
    for c in changes.stdout.split():
        files = tuple(_run(["git", "show", f"{c}:{path}"], repo).stdout for path in (compose_path, PRELAUNCH_PATH))
        if files == want:
            found.append(c)
    return found


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("app_compose", type=Path)
    parser.add_argument("--target", choices=TARGETS, default="staging",
                        help="deployment target compose/phala pair (default staging)")
    parser.add_argument("--commit", help="the deployed commit (omit to list candidate main commits)")
    parser.add_argument("--base-ref", default="origin/main", help="reviewed branch (default origin/main)")
    parser.add_argument("--repo", default=None, help=f"expected GitHub repository of the remote (default {DEFAULT_REPO})")
    parser.add_argument("--no-fetch", action="store_true", help="do not `git fetch` the base ref first")
    parser.add_argument("--skip-ci-check", action="store_true",
                        help="DANGEROUS: do not require green `ci-required` push runs (no gh / API access)")
    args = parser.parse_args(argv)
    raw = args.app_compose.read_bytes()
    if not args.commit:
        if not args.no_fetch:
            remote, _, branch = args.base_ref.partition("/")
            _run(["git", "fetch", "--quiet", remote, branch], REPO_ROOT)
        found = find_commits(REPO_ROOT, args.base_ref, raw, target=args.target)
        for c in found:
            print(f"candidate: {c} (compose file and pre-launch.sh equal the document from here until the next change)")
        print("re-run with --commit <candidate> (normally the newest)" if found else
              f"no commit on the first-parent chain of {args.base_ref} has this compose file and pre-launch.sh",
              file=sys.stderr)
        return 2 if found else 1
    with tempfile.TemporaryDirectory() as tmp:
        export = Path(tmp) / "deployed"
        errors, notes = provenance(REPO_ROOT, args.base_ref, args.commit, export, fetch=not args.no_fetch,
                                   ci_check=not args.skip_ci_check, expected_repo=args.repo or DEFAULT_REPO,
                                   target=args.target)
        for note in notes:
            print(note, file=sys.stderr if note.startswith(("WARNING", "REMINDER")) else sys.stdout)
        if args.skip_ci_check:
            print("!" * 72 + "\nWARNING: CI results not verified (--skip-ci-check). Do not rely on this run alone.\n"
                  + "!" * 72, file=sys.stderr)
        if export.is_dir():
            doc_errors, info = verify(raw, export / "deploy" / "tee", target=args.target)
            errors += doc_errors
            for key, value in sorted(info.items()):
                print(f"platform field {key}: {json.dumps(value)}")
        elif not errors:
            errors.append("internal: the deployed commit's files were not exported")
    for err in errors:
        print(f"verify_app_compose: {err}", file=sys.stderr)
    if errors:
        return 1
    print(f"app_compose.json matches reviewed, pinned commit {args.commit}")
    print("compose_hash:", hashlib.sha256(raw).hexdigest())
    return 0


if __name__ == "__main__":
    sys.exit(main())
