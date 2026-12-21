#!/usr/bin/env python3
"""Pre-deploy guard: every `${NAME:?required}` in a TEE compose file must have a
non-empty value in the encrypted env file you pass to `phala deploy -e`.

A missing value makes Compose refuse to start inside the CVM after the old
gateway has already stopped (prod is one CVM), so run this first:

    python3 deploy/tee/check_env_file.py deploy/tee/docker-compose.prod.yaml <env-file>

Prints only variable NAMES, never values. Exit 0 = OK, 1 = problems.
"""
import re
import sys
from urllib.parse import urlsplit

MIN_BYTES = {
    "MALIBU_SUPPORT_WEBHOOK_SECRET": 32,
    "MALIBU_SUPPORT_AGENT_TOKEN": 32,
    "MALIBU_SUPPORT_APPROVER_TOKEN": 32,
}
HTTPS_ONLY = ("MALIBU_SUPPORT_WEBHOOK_URL",)
# In TEE deployments, the peer replication seed is derived in-enclave by
# peer-key-init from dstack getKey("malibu-gateway-peer/v1") and written to a
# tmpfs file. Env-supplied seeds are refused because os.Unsetenv does not hide
# them from /proc or compose env.
FORBIDDEN_TEE_ENVS = (
    "MACPROVIDER_GATEWAY_PEER_KEY_SEED",
    "MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS",
)


def parse_env(text):
    env = {}
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        k, v = line.split("=", 1)
        k = k.strip()
        if k.startswith("export "):
            k = k[len("export "):].strip()
        v = v.strip()
        if len(v) >= 2 and v[0] == v[-1] and v[0] in "\"'":
            v = v[1:-1]
        else:
            # Compose env files: an unquoted " #" starts a comment.
            v = re.split(r"\s+#", v, maxsplit=1)[0].strip()
        env[k] = v
    return env


def check(compose_text, env_text):
    required = sorted(set(re.findall(r"\$\{([A-Z][A-Z0-9_]*):?\?[^}]*\}", compose_text)))
    env = parse_env(env_text)
    errors = []
    for bad in FORBIDDEN_TEE_ENVS:
        if bad in env and env[bad].strip():
            errors.append(f"{bad}: forbidden in TEE env files (use peer-key-init and MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE)")
    for name in required:
        val = env.get(name, "")
        if not val.strip():
            errors.append(f"{name}: missing or empty")
            continue
        if name in MIN_BYTES and len(val.strip().encode()) < MIN_BYTES[name]:
            errors.append(f"{name}: shorter than {MIN_BYTES[name]} bytes")
        if name in HTTPS_ONLY:
            u = urlsplit(val.strip())
            if u.scheme != "https" or not u.hostname or u.username or u.password or u.fragment:
                errors.append(f"{name}: must be an https URL with a host and no userinfo or fragment")
            elif not re.fullmatch(r"[a-z0-9.\-:]+", u.hostname):
                # Catches template placeholders such as <worker-url>; DNS names, IP literals still pass.
                errors.append(f"{name}: host has characters outside DNS/IP form (placeholder left in?)")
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
