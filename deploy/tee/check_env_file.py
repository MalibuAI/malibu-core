#!/usr/bin/env python3
"""Pre-deploy guard: every `${NAME:?required}` in a TEE compose file must have a
non-empty value in the encrypted env file you pass to `phala deploy -e`.

A missing value makes Compose refuse to start inside the CVM after the old
gateway has already stopped (prod is one CVM), so run this first:

    python3 deploy/tee/check_env_file.py deploy/tee/docker-compose.prod.yaml <env-file>

Prints only variable NAMES, never values. Exit 0 = OK, 1 = problems.
"""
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
# In TEE deployments, the peer replication seed is derived in-enclave by
# peer-key-init from dstack getKey("malibu-gateway-peer/v1") and written to a
# tmpfs file. Env-supplied seeds are refused because os.Unsetenv does not hide
# them from /proc or compose env.
FORBIDDEN_TEE_ENVS = (
    "MACPROVIDER_GATEWAY_PEER_KEY_SEED",
    "MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS",
)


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
