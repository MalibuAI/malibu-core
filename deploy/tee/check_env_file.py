#!/usr/bin/env python3
"""Pre-deploy guard: every `${NAME:?required}` in a TEE compose file must have a
non-empty value in the encrypted env file you pass to `phala deploy -e`.

A missing value makes Compose refuse to start inside the CVM after the old
containers have already stopped, so run this first:

    python3 deploy/tee/check_env_file.py deploy/tee/docker-compose.prod.yaml <env-file>

For a prod file in attested-upstream mode (README "Attested upstream") it also
checks what Compose cannot: the three registry-login values, that the policy
hashes to the measured literal, and that TEE_ROUTER_UPSTREAM_URL is gone. In
both prod modes it applies config-init's rules to the models fragment.

Prints only variable NAMES, never values. Exit 0 = OK, 1 = problems.
"""
import base64
import binascii
import hashlib
import json
import math
import re
import sys
from urllib.parse import urlsplit

MIN_BYTES = {
    "MALIBU_SUPPORT_WEBHOOK_SECRET": 32,
    "MALIBU_SUPPORT_AGENT_TOKEN": 32,
    "MALIBU_SUPPORT_APPROVER_TOKEN": 32,
    "GATEWAY_ADMIN_KEY": 32,
    "GATEWAY_REPLICATION_KEY": 32,
    "GATEWAY_ADMIN_READ_KEY": 32,
}
# The gateway refuses to start when a scoped operator key equals another
# scoped key or one of the other credentials below (the same pairs as
# gateway/internal/config/admin.go). Pairs among the other credentials are
# not compared here.
SCOPED_KEYS = (
    "GATEWAY_ADMIN_KEY",
    "GATEWAY_REPLICATION_KEY",
    "GATEWAY_ADMIN_READ_KEY",
)
OTHER_CREDENTIALS = (
    "COORDINATOR_OPERATOR_KEY",
    "COORDINATOR_SERVICE_TOKEN",
    "MALIBU_SUPPORT_AGENT_TOKEN",
    "MALIBU_SUPPORT_APPROVER_TOKEN",
)
HTTPS_ONLY = ("MALIBU_SUPPORT_WEBHOOK_URL", "MACPROVIDER_GATEWAY_PEER_URL")
# Optional gateway credential (`${NAME:-}` in the compose file): the name must
# be in the env file (allowed_envs is built from its keys), the value may be
# empty; when set it must be long enough, not repetitive, and differ from
# every other value in the env file (the gateway refuses reuse of its own
# credentials at startup; the file holds more of them than the gateway sees).
OPTIONAL_PAYOUT_TOKEN = "COORDINATOR_PAYOUT_TOKEN"
OPTIONAL_PAYOUT_TOKEN_MIN_BYTES = 32
# Optional relay video buyer reference (`${NAME:-}`, SPEC-006-R033): both
# names must be in the env file; empty values send no reference and refuse
# relay start frames. When set, the secret follows the payout-token rules and
# every base is an absolute https URL without userinfo, query or fragment.
OPTIONAL_RELAY_BASE_URLS = "MALIBU_RELAY_BASE_URLS"
OPTIONAL_RELAY_BUYER_REF_SECRET = "MALIBU_RELAY_BUYER_REF_SECRET"
OPTIONAL_RELAY_BUYER_REF_SECRET_MIN_BYTES = 32
# In TEE deployments, the peer replication seed is derived in-enclave by
# peer-key-init from dstack getKey("malibu-gateway-peer/v1") and written to a
# tmpfs file. Env-supplied seeds are refused because os.Unsetenv does not hide
# them from /proc or compose env.
FORBIDDEN_TEE_ENVS = (
    "MACPROVIDER_GATEWAY_PEER_KEY_SEED",
    "MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS",
)


ATTESTED_IMAGE = "ghcr.io/malibuai/malibu-core-tee-router-attested@sha256:"
POLICY_SHA_LINE = re.compile(r'^ *TEE_ROUTER_UPSTREAM_POLICY_SHA256: "([0-9a-f]{64})"$', re.M)
SEALED_ROUTE_GUARD = "grep 'ehbp_upstream_url' /tmp/models.yaml"
FLOP_SUBMIT_URL_GUARD = "grep -q 'coordinator_flop_submit_url' /tmp/models.yaml"
SEALED_ROUTE_LINE = re.compile(r"^ +ehbp_upstream_url: http://127\.0\.0\.1:18443$")


def _b64(val):
    try:
        return base64.b64decode(val, validate=True)
    except (binascii.Error, ValueError):
        return None


def check_attested(compose_text, env):
    """Env errors that Compose does not report for an attested prod file."""
    errors = []
    if _unquoted(env.get("DSTACK_DOCKER_REGISTRY", "")) != "ghcr.io":
        errors.append("DSTACK_DOCKER_REGISTRY: must be ghcr.io (the attested tee-router image is private)")
    for name in ("DSTACK_DOCKER_USERNAME", "DSTACK_DOCKER_PASSWORD"):
        if not _unquoted(env.get(name, "")):
            errors.append(f"{name}: missing or empty (the attested tee-router image is private)")
    if "TEE_ROUTER_UPSTREAM_URL" in env:
        errors.append("TEE_ROUTER_UPSTREAM_URL: must not be set in attested-upstream mode (allowed_envs would not verify)")
    want = POLICY_SHA_LINE.findall(compose_text)
    policy = _b64(_unquoted(env.get("TEE_ROUTER_UPSTREAM_POLICY_B64", "")))
    if len(want) != 1:
        errors.append("the compose file needs exactly one TEE_ROUTER_UPSTREAM_POLICY_SHA256 literal")
    elif not policy or hashlib.sha256(policy).hexdigest() != want[0]:
        errors.append("TEE_ROUTER_UPSTREAM_POLICY_B64: does not decode to the policy whose sha256 the compose file pins")
    else:
        errors += check_sealed_routes_in_policy(policy, env)
    return errors


ROUTE_START = re.compile(r"^ *- id: *(\S+?) *$")
ROUTE_UPSTREAM_ID = re.compile(r"^ +upstream_id: *(\S+?) *$")


def sealed_route_models(fragment):
    """(route id, model sent upstream) for every route with an ehbp_upstream_url.

    Block-style routes only: a flow-style route (`- {id: m, ehbp_upstream_url: ...}`)
    never gets here, because check_models_fragment (and config-init) require
    every line that mentions ehbp_upstream_url to be exactly SEALED_ROUTE_LINE."""
    out, route, upstream, sealed = [], None, None, False
    for line in fragment.split("\n") + ["- id: <end>"]:
        start = ROUTE_START.match(line)
        if start:
            if route is not None and sealed:
                out.append((route, upstream or route))
            route, upstream, sealed = start.group(1).strip("'\""), None, False
            continue
        up = ROUTE_UPSTREAM_ID.match(line)
        if up:
            upstream = up.group(1).strip("'\"")
        if "ehbp_upstream_url" in line:
            sealed = True
    return out


def check_sealed_routes_in_policy(policy, env):
    """A sealed route whose backend model is not in the policy would be refused
    by tee-router (model_not_allowed), and with tee_sealed_only on it gets no
    plaintext either: the model would be dead."""
    try:
        models = {m.strip().lower() for m in json.loads(policy).get("models", []) if isinstance(m, str)}
    except (ValueError, AttributeError):
        return ["TEE_ROUTER_UPSTREAM_POLICY_B64: not a JSON policy with a models list"]
    fragment = _b64(_unquoted(env.get("ROUTER_BACKEND_MODELS_YAML_B64", "")))
    if fragment is None:
        return []  # check_models_fragment reports it
    errors = []
    for route, model in sealed_route_models(fragment.decode("utf-8", "replace")):
        if model.lower() not in models:
            errors.append(f"ROUTER_BACKEND_MODELS_YAML_B64: sealed route {route!r} sends a model the upstream policy does not allow; drop its ehbp_upstream_url or extend the policy")
    return errors


def check_relay_buyer_ref(compose_text: str, env: dict[str, str]) -> list[str]:
    errors: list[str] = []
    if re.search(r"\$\{" + OPTIONAL_RELAY_BASE_URLS + r":-\}", compose_text):
        if OPTIONAL_RELAY_BASE_URLS not in env:
            errors.append(f"{OPTIONAL_RELAY_BASE_URLS}: missing (keep the name in the env file; an empty value is allowed)")
        else:
            for i, raw in enumerate(p.strip() for p in _unquoted(env[OPTIONAL_RELAY_BASE_URLS]).split(",")):
                if not raw:
                    continue
                u = urlsplit(raw)
                if u.scheme != "https" or not u.hostname or u.username or u.password or u.query or u.fragment or "?" in raw or "#" in raw:
                    errors.append(f"{OPTIONAL_RELAY_BASE_URLS}: entry {i + 1} must be an absolute https URL without userinfo, query or fragment")
    name = OPTIONAL_RELAY_BUYER_REF_SECRET
    if re.search(r"\$\{" + name + r":-\}", compose_text):
        if name not in env:
            errors.append(f"{name}: missing (keep the name in the env file; an empty value is allowed)")
        else:
            secret = _unquoted(env[name]).strip()
            if secret:
                if len(secret.encode()) < OPTIONAL_RELAY_BUYER_REF_SECRET_MIN_BYTES:
                    errors.append(f"{name}: shorter than {OPTIONAL_RELAY_BUYER_REF_SECRET_MIN_BYTES} bytes")
                elif _entropy_bits_per_byte(secret) < 3.5:
                    errors.append(f"{name}: too repetitive (generate it with openssl rand -hex 32)")
                for other in sorted(env):
                    if other != name and secret == _unquoted(env[other]).strip():
                        errors.append(f"{name}: must differ from {other}")
    return errors


def check_models_fragment(env, *, check_sealed_routes=True):
    """The rules of the config-init fragment guard, before the deploy."""
    errors = []
    fragment = _b64(_unquoted(env.get("ROUTER_BACKEND_MODELS_YAML_B64", "")))
    lines = (fragment or b"").decode("utf-8", "replace").split("\n")
    if fragment is not None and "@@" in fragment.decode("utf-8", "replace"):
        errors.append("ROUTER_BACKEND_MODELS_YAML_B64: placeholder token (@@); config-init refuses it")
    if any(line and not line.startswith(" ") for line in lines):
        errors.append("ROUTER_BACKEND_MODELS_YAML_B64: must be indented under router_backend; config-init refuses it")
    # config-init drops image_max_concurrency, auto_routing_enabled, and flop_proof_enabled lines before the character rules.
    lines = [line for line in lines if not re.match(r"^ *(?:image_max_concurrency|auto_routing_enabled|flop_proof_enabled) *:", line)]
    if fragment is None or any(c in line for line in lines for c in "!&*\\"):
        errors.append("ROUTER_BACKEND_MODELS_YAML_B64: not base64, or uses YAML tags, anchors, aliases or backslash escapes; config-init refuses it")
    if fragment is not None and any(b not in range(0x20, 0x7f) and b != 0x0a for b in fragment):
        errors.append("ROUTER_BACKEND_MODELS_YAML_B64: must be printable ASCII (no CR or other line breaks); config-init refuses it")
    if any("snapshot_" in line for line in lines):
        errors.append("ROUTER_BACKEND_MODELS_YAML_B64: must not load a route snapshot; config-init refuses it")
    if any("coordinator_flop_submit_url" in line for line in lines):
        errors.append("ROUTER_BACKEND_MODELS_YAML_B64: must not override coordinator_flop_submit_url; config-init refuses it")
    if check_sealed_routes and any("ehbp_upstream_url" in line and not SEALED_ROUTE_LINE.match(line) for line in lines):
        errors.append("ROUTER_BACKEND_MODELS_YAML_B64: every ehbp_upstream_url must be http://127.0.0.1:18443; config-init refuses it")
    return errors


def parse_env_entries(text):
    entries = []
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        k, v = line.split("=", 1)
        k = re.sub(r"^export\s+", "", k.strip()).strip()
        v = v.strip()
        if len(v) >= 2 and v[0] == v[-1] and v[0] in "\"'":
            v = v[1:-1]
        else:
            # Compose env files: an unquoted " #" starts a comment.
            v = re.split(r"\s+#", v, maxsplit=1)[0].strip()
        entries.append((k, v))
    return entries


def parse_env(text):
    return dict(parse_env_entries(text))


def _unquoted(val):
    """The value without one pair of surrounding quotes, as the env loader reads it."""
    val = val.strip()
    if len(val) >= 2 and val[0] == val[-1] and val[0] in "'\"":
        return val[1:-1]
    return val


def _entropy_bits_per_byte(value):
    data = value.encode()
    if not data:
        return 0.0
    counts = {}
    for b in data:
        counts[b] = counts.get(b, 0) + 1
    return -sum((c / len(data)) * math.log2(c / len(data)) for c in counts.values())


def check(compose_text, env_text):
    required = sorted(set(re.findall(r"\$\{([A-Z][A-Z0-9_]*):?\?[^}]*\}", compose_text)))
    entries = parse_env_entries(env_text)
    env = {}
    errors = []
    forbidden_seen = set()
    dup_seen = set()
    for k, v in entries:
        if k in FORBIDDEN_TEE_ENVS and k not in forbidden_seen:
            forbidden_seen.add(k)
            errors.append(f"{k}: forbidden in TEE env files (use peer-key-init and MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE)")
        if k in env and k not in dup_seen:
            dup_seen.add(k)
            errors.append(f"{k}: duplicate key in env file")
        env[k] = v
    for name in required:
        val = env.get(name, "")
        if not val.strip():
            errors.append(f"{name}: missing or empty")
            continue
        if name in MIN_BYTES and len(_unquoted(val).encode()) < MIN_BYTES[name]:
            errors.append(f"{name}: shorter than {MIN_BYTES[name]} bytes")
        if name in HTTPS_ONLY:
            u = urlsplit(val.strip())
            if u.scheme != "https" or not u.hostname or u.username or u.password or u.fragment:
                errors.append(f"{name}: must be an https URL with a host and no userinfo or fragment")
            elif not re.fullmatch(r"[a-z0-9.\-:]+", u.hostname):
                # Catches template placeholders such as <worker-url>; DNS names, IP literals still pass.
                errors.append(f"{name}: host has characters outside DNS/IP form (placeholder left in?)")
            elif name == "MACPROVIDER_GATEWAY_PEER_URL" and not re.fullmatch(
                r"https://[a-z0-9.\-]+(:[0-9]{1,5})?", val.strip()
            ):
                errors.append(f"{name}: must be https://host[:port] without a path or query")
    if re.search(r"\$\{" + OPTIONAL_PAYOUT_TOKEN + r":-\}", compose_text):
        if OPTIONAL_PAYOUT_TOKEN not in env:
            errors.append(f"{OPTIONAL_PAYOUT_TOKEN}: missing (keep the name in the env file; an empty value is allowed)")
        else:
            payout = _unquoted(env[OPTIONAL_PAYOUT_TOKEN]).strip()
            if payout:
                if len(payout.encode()) < OPTIONAL_PAYOUT_TOKEN_MIN_BYTES:
                    errors.append(f"{OPTIONAL_PAYOUT_TOKEN}: shorter than {OPTIONAL_PAYOUT_TOKEN_MIN_BYTES} bytes")
                elif _entropy_bits_per_byte(payout) < 3.5:
                    errors.append(f"{OPTIONAL_PAYOUT_TOKEN}: too repetitive (generate it with openssl rand -hex 32)")
                for other in sorted(env):
                    if other != OPTIONAL_PAYOUT_TOKEN and payout == _unquoted(env[other]).strip():
                        errors.append(f"{OPTIONAL_PAYOUT_TOKEN}: must differ from {other}")
    errors += check_relay_buyer_ref(compose_text, env)
    if ATTESTED_IMAGE in compose_text:
        errors += check_attested(compose_text, env)
    if (SEALED_ROUTE_GUARD in compose_text or FLOP_SUBMIT_URL_GUARD in compose_text) and env.get("ROUTER_BACKEND_MODELS_YAML_B64", "").strip():
        errors += check_models_fragment(env, check_sealed_routes=SEALED_ROUTE_GUARD in compose_text)
    seen = {}
    for name in OTHER_CREDENTIALS + SCOPED_KEYS:
        val = _unquoted(env.get(name, ""))
        if name not in required or not val:
            continue
        if name in SCOPED_KEYS and val in seen:
            errors.append(f"{name}: must differ from {seen[val]}")
        seen.setdefault(val, name)
    return required, errors


def main(argv):
    if len(argv) != 3:
        print(__doc__.strip(), file=sys.stderr)
        return 2
    with open(argv[1], encoding="utf-8") as f:
        compose_text = f.read()
    with open(argv[2], encoding="utf-8") as f:
        env_text = f.read()
    required, errors = check(compose_text, env_text)
    for e in errors:
        print(f"check_env_file: {e}", file=sys.stderr)
    if errors:
        print(f"check_env_file: FAIL ({len(errors)} of {len(required)} required names)", file=sys.stderr)
        return 1
    print(f"check_env_file: OK ({len(required)} required names set)")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
