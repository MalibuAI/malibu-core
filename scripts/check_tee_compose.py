#!/usr/bin/env python3
"""Exact-match guard for the TEE staging deployment (deploy/tee/).

Two layers, both fail closed:

1. Canonical text. deploy/tee/docker-compose.staging.yaml and
   deploy/tee/pre-launch.sh must equal the canonical texts at the end of this
   file byte for byte, and deploy/tee/phala.toml must parse to the canonical
   document. The only variable parts are the pin fields (the two Malibu image
   digests, their `# image-inputs-id:` lines,
   TEE_ROUTER_BINARY_ZDR_PROOF_SHA256, `x-malibu-pin-state`) and the seccomp
   profile and its sha256, which are derived from
   security/confinement/gateway-tee.seccomp.json. Any change to the
   deployment therefore has to change this file in the same diff.
2. Invariants. Independently of the canonical text, the parsed files must
   keep the security invariants (hardening on every service, exact mounts,
   ports, images, commands and security_opt, the confinement overlay,
   `${NAME:?...}`-only secrets (the three optional DB_IMPORT_* values of the
   db-import one-shot are the only `${NAME:-}`), `$`-free templates, single validated
   placeholders, the gateway config key allowlist and security flags, the
   Caddyfile PROXY / client-IP rules, the port policy and the seccomp
   installation). This catches a reviewer updating the canonical text and the
   deployment together in an unsafe way.

While `x-malibu-pin-state: unpinned` every pin field must be the literal
`<pin>`; while `pinned` every pin field must be hex (CI then rebuilds and
compares, deploy/tee/build-images.sh). `--require-pinned` is the pre-deploy
gate. The README's quoted profile sha256 and env-name list are checked against
the derived values too.

Usage: python3 scripts/check_tee_compose.py [--require-pinned]
"""

from __future__ import annotations

import argparse
import difflib
import copy
import hashlib
import json
import os
import re
import stat
import subprocess
import sys
import tomllib
from urllib.parse import urlsplit
from pathlib import Path
from typing import Any

import yaml

REPO_ROOT = Path(__file__).resolve().parent.parent
TEE_DIR = REPO_ROOT / "deploy" / "tee"
DEFAULT_COMPOSE = TEE_DIR / "docker-compose.staging.yaml"
DEFAULT_PHALA = TEE_DIR / "phala.toml"
DEFAULT_PROD_COMPOSE = TEE_DIR / "docker-compose.prod.yaml"
DEFAULT_PROD_PHALA = TEE_DIR / "phala.prod.toml"
DEFAULT_STANDBY_COMPOSE = TEE_DIR / "docker-compose.standby.yaml"
DEFAULT_STANDBY_PHALA = TEE_DIR / "phala.standby.toml"
DEFAULT_PRELAUNCH = TEE_DIR / "pre-launch.sh"
DEFAULT_OVERLAY = REPO_ROOT / "security" / "confinement" / "malibu-core-tee.compose.confinement.yaml"
DEFAULT_PROFILE = REPO_ROOT / "security" / "confinement" / "gateway-tee.seccomp.json"
DEFAULT_README = TEE_DIR / "README.md"

SECCOMP_PATH = "/dstack/malibu-confinement/gateway-tee.seccomp.json"
DSTACK_SOCKET = "/var/run/dstack.sock"
NNP = "no-new-privileges:true"
EDGE = "edge"
CADDY_IP = "172.30.250.2"
NETNS_IP = "172.30.250.3"
DB_IMPORT_IP = "172.30.250.4"
STANDBY_SUBNET = "172.30.251.0/29"
STANDBY_CADDY_IP = "172.30.251.2"
STANDBY_NETNS_IP = "172.30.251.3"
GATEWAY_PORT = 9443
PEER_PORT = 9444
PROD_HTTPS_INTERNAL_PORT = 8443
PUBLISHED_PORT = 8080
SHARED_GATEWAY_DATA_VOLUME = {"name": "malibu-tee-prod_gateway-data"}
SHARED_CADDY_DATA_VOLUME = {"name": "malibu-tee-prod_caddy-data-v2"}
PEER_KEY_TMPFS_OPTS = ["size=1m", "mode=0700", "uid=65532", "gid=65532"]
TEE_ROUTER_LISTEN = "127.0.0.1:18443"
URL_RE_LINE = "url_re='^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$$'"
MODEL_RE_LINE = "model_re='^[A-Za-z0-9._/:-]{1,128}$$'"
URL_PLACEHOLDERS = {
    "GATEWAY_PUBLIC_BASE_URL",
    "COORDINATOR_BUYER_URL",
    "COORDINATOR_OPERATOR_URL",
    "ROUTER_BACKEND_BASE_URL",
}
MODEL_PLACEHOLDERS = {"TEE_STAGING_MODEL_ID", "TEE_STAGING_UPSTREAM_MODEL_ID"}
GATEWAY_PLACEHOLDER_PATHS: dict[str, tuple[Any, ...]] = {
    "GATEWAY_PUBLIC_BASE_URL": ("public", "base_url"),
    "COORDINATOR_BUYER_URL": ("coordinator", "buyer_url"),
    "COORDINATOR_OPERATOR_URL": ("coordinator", "operator_url"),
    "ROUTER_BACKEND_BASE_URL": ("router_backend", "base_url"),
    "TEE_STAGING_MODEL_ID": ("router_backend", "models", 0, "id"),
    "TEE_STAGING_UPSTREAM_MODEL_ID": ("router_backend", "models", 0, "upstream_id"),
}
GATEWAY_CONFIG_KEYS = {
    "auth", "auth.demo", "auth.demo.signing_secret", "auth.github_oauth_enabled", "auth.key_hash",
    "auth.key_hash_secret", "auth.key_prefix", "auth.wallet_sessions", "auth.wallet_sessions.enabled",
    "coordinator", "coordinator.buyer_url", "coordinator.client_cert_pem", "coordinator.client_key_pem",
    "coordinator.operator_key", "coordinator.operator_url",
    "coordinator.payout_token", "coordinator.require_settlement_trailers", "coordinator.service_token",
    "features", "features.ehbp", "features.ehbp.enabled", "features.ehbp.max_request_bytes",
    "features.instant_signup", "features.instant_signup.enabled",
    "kill_switch", "kill_switch.all_public_api", "kill_switch.demo_only", "kill_switch.instant_signup_off",
    "listen", "listen.bind_address", "listen.port", "proxy", "proxy.trusted_cidrs", "public", "public.base_url",
    "router_backend", "router_backend.api_key", "router_backend.base_url", "router_backend.breaker_cooldown_s",
    "router_backend.breaker_failure_threshold", "router_backend.enabled", "router_backend.max_concurrency",
    "router_backend.models", "router_backend.models[].context_window", "router_backend.models[].ehbp_enabled",
    "router_backend.models[].ehbp_inbound_token", "router_backend.models[].ehbp_upstream_url",
    "router_backend.models[].id", "router_backend.models[].max_output_tokens", "router_backend.models[].owned_by",
    "router_backend.models[].reasoning", "router_backend.models[].response_format", "router_backend.models[].tools",
    "router_backend.models[].upstream_id", "router_backend.per_model_concurrency",
    "router_backend.slot_queue_max_depth", "router_backend.slot_queue_max_wait_ms", "router_backend.timeout_s",
    "storage", "storage.db_path", "storage.driver",
}
GATEWAY_PINNED_VALUES: dict[tuple[str, ...], Any] = {
    ("storage", "driver"): "sqlite",
    ("storage", "db_path"): "/var/lib/malibu-gateway/gateway.db",
    ("features", "ehbp", "max_request_bytes"): 2097152,
    ("coordinator", "require_settlement_trailers"): False,
    # mTLS client certificate (base64 PEM) from the encrypted env.
    ("coordinator", "client_cert_pem"): "env:COORDINATOR_CLIENT_CERT_PEM",
    ("coordinator", "client_key_pem"): "env:COORDINATOR_CLIENT_KEY_PEM",
    # Optional payout-route credential from the encrypted env (may be empty).
    ("coordinator", "payout_token"): "env:COORDINATOR_PAYOUT_TOKEN",
    ("kill_switch", "all_public_api"): False,
    # API key format: changing either invalidates every issued key.
    ("auth", "key_prefix"): "mp_",
    ("auth", "key_hash"): "hmac_sha256",
}
CADDY_DIRECTIVES = {
    "admin", "persist_config", "auto_https", "grace_period", "servers", "listener_wrappers", "proxy_protocol", "timeout",
    "fallback_policy", "log", "output", "reverse_proxy", "header_up",
}
CADDY_DIRECTIVE_COUNTS = {"servers": 1, "listener_wrappers": 1, "proxy_protocol": 1, "fallback_policy": 1,
                          "reverse_proxy": 1, "header_up": 3, "admin": 1, "log": 1, "output": 1,
                          "grace_period": 1}

MALIBU_OWNER = "malibuai"
CADDY_IMAGE = "caddy:2.11.9-alpine@sha256:fc9cbc100585871d18d4e451cca7021785c90a7006087427ae5ceb3e4efe6424"
PAUSE_IMAGE = "registry.k8s.io/pause:3.10.1@sha256:e5b941ef8f71de54dc3a13398226c269ba217d06650a21bd3afcf9d890cf1f41"
THIRD_PARTY_IMAGES = {"config-init": CADDY_IMAGE, "caddy": CADDY_IMAGE, "netns": PAUSE_IMAGE}
IMAGE_RE = re.compile(r"^[a-z0-9][a-z0-9./_-]*(:[A-Za-z0-9._-]+)?@sha256:[0-9a-f]{64}$")
COMMIT_RE = re.compile(r"^[0-9a-f]{40}$")
NON_ASCII_RE = re.compile(r"[^\x20-\x7e\n]")
HEX64_RE = re.compile(r"^[0-9a-f]{64}$")
SECRET_ENV_RE = re.compile(r"(KEY|TOKEN|SECRET|PASSWORD)")
REQUIRED_REF_RE = re.compile(r"^\$\{(?P<name>[A-Z][A-Z0-9_]*):\?[^}$]*\}$")
# `${NAME:-}` (empty default, nothing else): only the optional db-import env.
OPTIONAL_REF_RE = re.compile(r"^\$\{(?P<name>[A-Z][A-Z0-9_]*):-\}$")
SECRET_FIELD_RE = re.compile(r"(^|_)(key|secret|token|password)$|^api_key$")

# Pin fields: the only parts of the compose file that may differ from the
# canonical text. Each pattern must match the given number of lines.
PIN_PATTERNS = [
    (re.compile(r"^(x-malibu-pin-state: )(pinned|unpinned)$", re.M), 1),
    (re.compile(r"^(    # image-source-commit: )(<pin>|[0-9a-f]{40})$", re.M), 2),
    (re.compile(r"^(    # image-inputs-id: )(<pin>|[0-9a-f]{64})$", re.M), 2),
    (re.compile(r"^(    image: (?:&gateway_image )?ghcr\.io/malibuai/malibu-core-(?:gateway|tee-router)@sha256:)(<pin>|[0-9a-f]{64})$", re.M), 2),
    (re.compile(r"^(      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: )(<pin>|[0-9a-f]{64})$", re.M), 1),
]
PIN_TOKEN = "<PIN>"
PROFILE_SHA_TOKEN = "<PROFILE_SHA256>"
PROFILE_JSON_TOKEN = "<PROFILE_JSON>"

PROJECT_NAME = "malibu-tee-staging"
TOP_LEVEL_KEYS = {"name", "x-malibu-pin-state", "x-malibu-templates", "services", "networks", "volumes"}
EXPECTED_TOP_VOLUMES = {"gateway-data": None, "staging-config": None}
EXPECTED_NETWORKS = {EDGE: {"driver": "bridge", "ipam": {"config": [{"subnet": "172.30.250.0/29"}]}}}
HARDENING = {"read_only", "cap_drop", "ipc", "pids_limit", "ulimits", "security_opt", "logging", "restart"}
ALLOWED_KEYS = {
    "config-init": HARDENING | {"image", "entrypoint", "command", "environment", "volumes", "network_mode"},
    "netns": HARDENING | {"image", "networks"},
    "caddy": HARDENING
    | {"image", "command", "user", "environment", "depends_on", "ports", "volumes", "networks", "cap_add", "tmpfs",
       "stop_grace_period"},
    "gateway": HARDENING
    | {"image", "command", "depends_on", "network_mode", "environment", "volumes", "tmpfs", "stop_grace_period"},
    "tee-router": HARDENING | {"image", "depends_on", "network_mode", "environment", "volumes", "tmpfs", "stop_grace_period"},
    "db-import": HARDENING | {"image", "command", "depends_on", "networks", "environment", "volumes", "tmpfs"},
}
# Services that run another service's pinned image (a YAML alias in the file).
SAME_IMAGE_AS = {"db-import": "gateway"}
EXPECTED_DEPENDS_ON = {
    "config-init": None,
    "netns": None,
    "caddy": {
        "config-init": {"condition": "service_completed_successfully", "restart": True},
        "gateway": {"condition": "service_started"},
    },
    # tee-router: compose stops the gateway (and caddy before it) first, so
    # in-flight sealed requests keep their tee-router until the gateway exits.
    "gateway": {
        "config-init": {"condition": "service_completed_successfully", "restart": True},
        "db-import": {"condition": "service_completed_successfully"},
        "netns": {"condition": "service_started"},
        "tee-router": {"condition": "service_started"},
    },
    "tee-router": {"netns": {"condition": "service_started"}},
    "db-import": {"config-init": {"condition": "service_completed_successfully"}},
}
PROD_GATEWAY_DEPENDS_ON = {
    "config-init": {"condition": "service_completed_successfully", "restart": True},
    "db-import": {"condition": "service_completed_successfully"},
    "peer-key-init": {"condition": "service_completed_successfully", "restart": True},
    "netns": {"condition": "service_started", "restart": True},
    "tee-router": {"condition": "service_started"},
}
PROD_CADDY_DEPENDS_ON = {
    "config-init": {"condition": "service_completed_successfully", "restart": True},
    "gateway": {"condition": "service_started"},
    "netns": {"condition": "service_started"},
}
PROD_CADDY_OPS_DEPENDS_ON = {
    "config-init": {"condition": "service_completed_successfully", "restart": True},
    "netns": {"condition": "service_started"},
}
EXPECTED_SECURITY_OPT = {
    "config-init": [NNP],
    "netns": [NNP],
    "caddy": [NNP],
    "gateway": [NNP],
    "tee-router": [NNP, f"seccomp:{SECCOMP_PATH}"],
    "db-import": [NNP],
}
DSTACK_SOCKET_MOUNT = {"type": "bind", "source": DSTACK_SOCKET, "target": DSTACK_SOCKET, "read_only": True}
EXPECTED_MOUNTS: dict[str, list[Any]] = {
    "config-init": ["staging-config:/out"],
    "netns": [],
    "caddy": ["staging-config:/etc/malibu:ro"],
    "gateway": ["staging-config:/etc/malibu:ro", "gateway-data:/var/lib/malibu-gateway"],
    "tee-router": [DSTACK_SOCKET_MOUNT],
    "db-import": ["staging-config:/etc/malibu:ro", "gateway-data:/var/lib/malibu-gateway"],
}
EXPECTED_TMPFS = {
    "config-init": [],
    "netns": [],
    "caddy": ["/tmp:rw,noexec,nosuid,nodev,size=16m"],
    "gateway": ["/tmp:rw,noexec,nosuid,nodev,size=32m"],
    "tee-router": ["/tmp:rw,noexec,nosuid,nodev,size=16m"],
    "db-import": ["/tmp:rw,noexec,nosuid,nodev,size=32m"],
}
EXPECTED_NETWORK_MODE = {
    "config-init": "none",
    "netns": None,
    "caddy": None,
    "gateway": "service:netns",
    "tee-router": "service:netns",
    "db-import": None,
}
EXPECTED_EDGE_IP = {"netns": NETNS_IP, "caddy": CADDY_IP, "db-import": DB_IMPORT_IP}
# Caddy starts only after the gateway answers /readyz on its internal
# address (accepting new work and DB answering), and SIGTERM during the wait
# exits at once. CADDY_GRACE_PERIOD bounds Caddy's graceful stop inside
# STOP_GRACE_PERIOD.
CADDY_READY_WAIT = (
    "trap 'exit 0' TERM; until wget -q -T 2 -O /dev/null http://172.30.250.3:9443/readyz; "
    "do sleep 1; done; exec "
)
CADDY_GRACE_PERIOD = "60s"
# Prod: longer than any answer, for a gateway that gives up the primary role.
# The supervisor below bounds a container stop to 60 s itself.
PROD_CADDY_GRACE_PERIOD = "3720s"
# Prod runs one file in both roles (gateway role "auto"), so its public caddy
# is supervised: it opens on /readyz, closes when the gateway answers
# "closed", and opens again on the next /readyz, even if a client still holds
# the old one. `$$` is compose's escape.
PROD_CADDY_COMMAND = ["/bin/sh", "-c", """\
pid=
stop() {
  trap - TERM
  if [ -n "$$pid" ]; then
    kill -TERM "$$pid"
    { sleep 60; kill -KILL "$$pid"; } &
    wait "$$pid"
  fi
  exit 0
}
trap stop TERM
pause() { sleep 1 & wait "$$!"; }
while :; do
  until wget -q -T 2 -O /dev/null http://172.30.250.3:9443/readyz; do pause; done
  caddy run --config /etc/caddy/Caddyfile --adapter caddyfile &
  pid="$$!"
  while kill -0 "$$pid"; do
    if [ "$$(wget -q -T 2 -O - http://172.30.250.3:9443/internal/front-door)" = closed ]; then
      kill -TERM "$$pid"
      break
    fi
    pause
  done
  while kill -0 "$$pid"; do
    if wget -q -T 2 -O /dev/null http://172.30.250.3:9443/readyz; then
      kill -KILL "$$pid"
      break
    fi
    pause
  done
  wait "$$pid"
  pid=
  pause
done
"""]
PROD_CADDY_OPS_COMMAND = ["caddy", "run", "--config", "/etc/caddy/Caddyfile.ops", "--adapter", "caddyfile"]
# The whole environment of both prod Caddy services: Go's proxy settings
# (HTTP_PROXY and the like) would send every proxied request, buyer
# credentials included, through another host without touching a Caddyfile.
PROD_CADDY_VOLUMES = ["prod-config:/etc/caddy:ro", "caddy-mtls:/etc/caddy-mtls:ro", "caddy-data:/var/lib/malibu-caddy-data"]
PROD_CADDY_ENV = {"GOMEMLIMIT": "256MiB", "XDG_DATA_HOME": "/var/lib/malibu-caddy-data",
                  "XDG_CONFIG_HOME": "/tmp/caddy-config"}
PROD_CADDY_OPS_ENV = {"GOMEMLIMIT": "64MiB", "XDG_DATA_HOME": "/tmp/caddy-data", "XDG_CONFIG_HOME": "/tmp/caddy-config"}
# Env names no prod service may set: they change where Go programs send
# traffic or which CAs and runtime behaviour they trust.
PROD_FORBIDDEN_ENV_RE = re.compile(r"(?i)^(?:.*_PROXY|PROXY|GODEBUG|SSL_CERT_(?:FILE|DIR)|GOFLAGS)$")
# config-init writes the Caddyfiles Caddy runs, so its whole command is
# pinned like the caddy commands: the route checks read the templates, and
# an extra line here could append to the rendered file after they pass.
# sha256 over the command list joined with NUL; after a reviewed change:
#   python3 scripts/check_tee_compose.py --print-expected prod-config-init-hash
PROD_CONFIG_INIT_COMMAND_SHA256 = "30461f791f20c53f6d78e04ad6c6d55284af2f5aee880adab69b0abf93783e90"
PROD_CADDY_OPS_IP = "172.30.250.5"
STANDBY_CADDY_READY_WAIT = (
    f"trap 'exit 0' TERM; until wget -q -T 2 -O /dev/null http://{STANDBY_NETNS_IP}:{GATEWAY_PORT}/healthz; "
    "do sleep 1; done; exec "
)
STANDBY_CADDY_COMMAND = ["/bin/sh", "-c", STANDBY_CADDY_READY_WAIT + "caddy run --config /etc/caddy/Caddyfile --adapter caddyfile"]
EXPECTED_COMMAND = {
    "gateway": ["-config", "/etc/malibu/gateway.yaml"],
    "db-import": ["-config", "/etc/malibu/gateway.yaml", "-import-db"],
    "caddy": ["/bin/sh", "-c", CADDY_READY_WAIT + "caddy run --adapter caddyfile --config /etc/malibu/Caddyfile"],
}
EXPECTED_RESTART = {"config-init": "no", "db-import": "no"}
# Overlay service -> staging service, and overlay keys a single-file dstack
# compose cannot carry verbatim (README "Hardening").
OVERLAY_SERVICES = {"tee-router": "tee-router", "macprovider-gateway": "gateway"}
OVERLAY_EXEMPT_KEYS = {"networks", "security_opt"}

TEE_ROUTER_LITERAL_ENV = {
    "GOMEMLIMIT": "900MiB",
    "TEE_ROUTER_LISTEN": TEE_ROUTER_LISTEN,
    "TEE_ROUTER_BOUNDARY": "tee",
    "TEE_ROUTER_REQUIRE_EHBP": "true",
    "TEE_ROUTER_STRICT_ZDR": "true",
    "TEE_ROUTER_TDX_QUOTE_SOCKET": DSTACK_SOCKET,
}
NOFILE_ULIMIT_SERVICES = ("caddy", "gateway", "tee-router")
EXPECTED_ULIMITS = {
    name: (
        {"core": {"soft": 0, "hard": 0}, "nofile": {"soft": 65536, "hard": 65536}}
        if name in NOFILE_ULIMIT_SERVICES
        else {"core": {"soft": 0, "hard": 0}}
    )
    for name in ALLOWED_KEYS
}
TEE_ROUTER_REF_ENV = {"TEE_ROUTER_UPSTREAM_URL", "TEE_ROUTER_UPSTREAM_API_KEY", "TEE_ROUTER_INBOUND_TOKEN"}
TEE_ROUTER_HASH_ENV = {"TEE_ROUTER_CONFINEMENT_HASH", "TEE_ROUTER_BINARY_ZDR_PROOF_SHA256"}
TEE_ROUTER_ENV = set(TEE_ROUTER_LITERAL_ENV) | TEE_ROUTER_REF_ENV | TEE_ROUTER_HASH_ENV

# Attested-upstream mode (SPEC-054-R010; prod only, deploy/tee/README.md
# "Attested upstream"): tee-router runs a privately built image with a backend
# adapter compiled in, and verifies the inference backend before every use. The
# upstream comes from a policy whose sha256 is a literal here; there is no
# upstream URL. Any one marker below puts the prod file in this mode, and then
# every attested rule applies (no half-configured state).
ATTESTED_IMAGE_REPO = f"ghcr.io/{MALIBU_OWNER}/malibu-core-tee-router-attested"
ATTESTED_BLOCK_RE = re.compile(
    r"^  tee-router:\n"
    r"    # attested-core-commit: ([0-9a-f]{40})\n"
    r"    # attested-overlay-commit: ([0-9a-f]{40})\n"
    r"    image: (ghcr\.io/malibuai/malibu-core-tee-router-attested@sha256:[0-9a-f]{64})\n",
    re.M,
)
# Each attested marker string appears exactly once in the whole file, inside
# the block above, so no decoy copy (e.g. under x-malibu-templates) can carry
# the commits or digest a verifier reads.
ATTESTED_UNIQUE_STRINGS = ("malibu-core-tee-router-attested", "attested-core-commit", "attested-overlay-commit")
ATTESTED_POLICY_LINE_RE = re.compile(r'^      TEE_ROUTER_UPSTREAM_POLICY_SHA256: "([0-9a-f]{64})"$', re.M)
TEE_ROUTER_ATTESTED_LITERAL_ENV = {**TEE_ROUTER_LITERAL_ENV, "TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM": "true"}
TEE_ROUTER_ATTESTED_REF_ENV = {"TEE_ROUTER_UPSTREAM_POLICY_B64", "TEE_ROUTER_UPSTREAM_API_KEY", "TEE_ROUTER_INBOUND_TOKEN"}
TEE_ROUTER_ATTESTED_ENV = (
    set(TEE_ROUTER_ATTESTED_LITERAL_ENV)
    | TEE_ROUTER_ATTESTED_REF_ENV
    | TEE_ROUTER_HASH_ENV
    | {"TEE_ROUTER_UPSTREAM_POLICY_SHA256"}
)
ATTESTED_MARKER_ENV = {
    "TEE_ROUTER_UPSTREAM_POLICY_SHA256",
    "TEE_ROUTER_UPSTREAM_POLICY_B64",
    "TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM",
}
# GOMEMLIMIT must leave the Go runtime headroom under the container limit.
ATTESTED_GOMEMLIMIT_MAX_PERCENT = 90
MEM_LIMIT_RE = re.compile(r"([1-9][0-9]*)([kmg])")
GOMEMLIMIT_RE = re.compile(r"([1-9][0-9]*)(MiB|GiB)")
# Compose keys a prod service may set (staging's set; prod config-init also
# mounts a tmpfs; netns publishes only the measured peer mTLS port; the attested
# tee-router adds mem_limit). tee-router never gets command, entrypoint or
# env_file: flags would override its env literals.
PEER_KEY_INIT_ALLOWED_KEYS = HARDENING | {"image", "command", "depends_on", "network_mode", "environment", "volumes", "tmpfs"}
PROD_ALLOWED_KEYS = {
    **ALLOWED_KEYS,
    "config-init": ALLOWED_KEYS["config-init"] | {"tmpfs"},
    "netns": ALLOWED_KEYS["netns"] | {"ports", "volumes"},
    "peer-key-init": PEER_KEY_INIT_ALLOWED_KEYS,
    "caddy-ops": ALLOWED_KEYS["caddy"] - {"stop_grace_period"},
}
STANDBY_ALLOWED_KEYS = {
    "config-init": PROD_ALLOWED_KEYS["config-init"],
    "peer-key-init": PEER_KEY_INIT_ALLOWED_KEYS,
    "netns": ALLOWED_KEYS["netns"] | {"volumes"},
    "caddy": ALLOWED_KEYS["caddy"],
    "gateway": ALLOWED_KEYS["gateway"],
}
PROD_PEER_KEY_INIT_ENV = {
    "MACPROVIDER_DSTACK_SOCKET": DSTACK_SOCKET,
    "MACPROVIDER_PEER_KEY_PATH": "malibu-gateway-peer/v1",
    "MACPROVIDER_PEER_KEY_OUT": "/run/malibu-peer/seed",
}
PROD_PEER_KEY_INIT_VOLUMES = [
    {"type": "bind", "source": DSTACK_SOCKET, "target": DSTACK_SOCKET, "read_only": True},
    "peer-key:/run/malibu-peer",
]
FORBIDDEN_PEER_SEED_ENVS = (
    "MACPROVIDER_GATEWAY_PEER_KEY_SEED",
    "MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS",
)
PROD_EXPECTED_COMMAND = {k: EXPECTED_COMMAND[k] for k in ("gateway", "db-import")}
# Prod image job cap (one account must fit a 4-image batch). Mirrors the gateway's
# config.MaxImageJobConcurrency and router.imageAccountCap.
PROD_IMAGE_MAX_CONCURRENCY_MIN = 16
IMAGE_MAX_CONCURRENCY_LIMIT = 64
PROD_FRAGMENT_IMAGE_CAP_GUARD = "sed -i '/^ *image_max_concurrency *:/d' /tmp/models.yaml"
# The models fragment is an unmeasured env value. These two measured lines keep
# it from sending sealed (EHBP) requests to a host outside the CVM: every
# mention of ehbp_upstream_url must be the plain loopback line, and the YAML
# spellings that could hide the key from grep (tags, anchors and aliases,
# backslash escapes) are refused, and so is a route snapshot, whose routes
# config-init never sees. Only printable ASCII is allowed: YAML also breaks
# lines at CR, NEL, LS and PS, which grep does not see as line ends.
PROD_FRAGMENT_SEALED_ROUTE_GUARDS = (
    "if grep -q '[!&*\\\\]' /tmp/models.yaml; then fail",
    "if grep -q 'snapshot_' /tmp/models.yaml; then fail",
    "if LC_ALL=C grep -q '[^ -~]' /tmp/models.yaml; then fail",
    "if grep 'ehbp_upstream_url' /tmp/models.yaml | grep -Evq "
    "'^ +ehbp_upstream_url: http://127\\.0\\.0\\.1:18443$$'; then fail",
)
PASS_FRAGMENT_KEYS = ("pass_replica_count", "pass_abuse_scoring")
PASS_FRAGMENT_REFUSAL_GUARD = (
    "if grep -Eq 'pass_replica_count|pass_abuse_scoring' /tmp/models.yaml; then "
    'fail "refusing pass_replica_count/pass_abuse_scoring in the models fragment '
    '(the measured template sets them)"; fi'
)
# The gateway drains in-flight HTTP for SHUTDOWN_DRAIN_SECONDS after SIGTERM,
# then runs the concurrent demand+support drain (3s), then waits up to 25s for
# seller reports (gateway/cmd/gateway/main.go). The stop grace period must
# outlast all three (45s + 3s + 25s + 2s margin = 75s), and the services in
# front of it (caddy) and beside it (tee-router, 15s drain) get the same grace
# so Docker's 10s default does not cut proxied requests first.
GATEWAY_LITERAL_ENV = {"GOMEMLIMIT": "1024MiB", "MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS": "45"}
STOP_GRACE_PERIOD = "75s"
STOP_GRACE_SERVICES = ("caddy", "gateway", "tee-router")
GATEWAY_ENV = {
    "GOMEMLIMIT",
    "MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS",
    "COORDINATOR_OPERATOR_KEY",
    "COORDINATOR_SERVICE_TOKEN",
    "COORDINATOR_PAYOUT_TOKEN",
    "COORDINATOR_CLIENT_CERT_PEM",
    "COORDINATOR_CLIENT_KEY_PEM",
    "MACPROVIDER_KEY_HASH_SECRET",
    "MACPROVIDER_DEMO_SIGNING_SECRET",
    "MALIBU_ROUTER_API_KEY",
    "TEE_ROUTER_INBOUND_TOKEN",
}
# The gateway's optional env values (`${NAME:-}`): coordinator.payout_token,
# the separate credential for the coordinator seller-ledger and account
# payout routes. An empty value leaves it unset (the gateway then sends the
# service token there), so a deploy may carry the name before the secret.
# MALIBU_RELAY_BASE_URLS and MALIBU_RELAY_BUYER_REF_SECRET: the relay video
# bases and the key of the per-account buyer reference sent to them
# (SPEC-006-R033). Empty: no reference is sent and relay start frames are
# refused; text-to-video is unaffected.
GATEWAY_OPTIONAL_ENV = {"COORDINATOR_PAYOUT_TOKEN", "MALIBU_RELAY_BASE_URLS", "MALIBU_RELAY_BUYER_REF_SECRET"}
# GOMEMLIMIT is a soft limit for Caddy's Go runtime (no mem_limit is set):
# GC works harder near it instead of letting the heap grow unbounded.
CADDY_ENV = {"GOMEMLIMIT": "256MiB", "XDG_CONFIG_HOME": "/tmp/caddy-config", "XDG_DATA_HOME": "/tmp/caddy-data"}
# db-import (deploy/tee/DB-IMPORT.md) reads only storage.driver and
# storage.db_path from the gateway config, so it carries no gateway secret:
# only the three optional import values (`${NAME:-}`: a normal deploy leaves
# them empty). It has no dstack socket: dstack 0.6 lets no app extend RTMR3,
# so there is nothing for it to measure.
DB_IMPORT_OPTIONAL_ENV = {"DB_IMPORT_URL", "DB_IMPORT_KEY", "DB_IMPORT_SHA256"}
DB_IMPORT_ENV = set(DB_IMPORT_OPTIONAL_ENV)
# The whole prod document is pinned by one hash, PROD_CANONICAL_SHA256, over
# the parsed file with only the fields a repin or the attested cutover changes
# masked (see prod_canonical_doc). Every command, entrypoint, user, mount,
# security option, environment and both templates are covered, so a changed
# value cannot slip past a check that reads only part of a service. A
# reviewed prod change updates the hash in the same PR:
#   python3 scripts/check_tee_compose.py --print-expected prod-hash
PROD_CANONICAL_SHA256 = "91fbb98dc9cdc5feec198bb779544043f1d9c1b0342875b2c893ab6f51e11bb4"
PROD_SEALED_ONLY_LINES = "features:\n  ehbp:\n    tee_sealed_only: true\n"
PRELAUNCH_BEGIN = "cat >\"$malibu_tmp\" <<'MALIBU_SECCOMP_PROFILE_EOF' || malibu_fail \"write $malibu_tmp\"\n"
PRELAUNCH_END = "\nMALIBU_SECCOMP_PROFILE_EOF\n"
# The registry-login variant of pre-launch.sh, allowed only while the prod
# compose file is in attested mode: the attested tee-router image is private,
# and the pre-launch script that would log in (Phala Cloud's default) is
# replaced by this one. It logs in only when the three encrypted values are
# set, and only to ghcr.io.
REGISTRY_ENVS = ("DSTACK_DOCKER_REGISTRY", "DSTACK_DOCKER_USERNAME", "DSTACK_DOCKER_PASSWORD")
PRELAUNCH_PUBLIC_HEADER = (
    "# This replaces the Phala Cloud default pre-launch script (registry login and\n"
    "# cleanup helpers); the images are public on GHCR, so no login is needed.\n"
)
PRELAUNCH_LOGIN_HEADER = (
    "# This replaces the Phala Cloud default pre-launch script (registry login and\n"
    "# cleanup helpers). The images are public on GHCR except the prod attested\n"
    "# tee-router image (deploy/tee/README.md \"Attested upstream\"); the block\n"
    "# before the final unset logs in to ghcr.io for it.\n"
)
REGISTRY_LOGIN_ANCHOR = "unset -f malibu_fail\n"
REGISTRY_LOGIN_BLOCK = """\
set +x
if [ -n "${DSTACK_DOCKER_REGISTRY:-}${DSTACK_DOCKER_USERNAME:-}${DSTACK_DOCKER_PASSWORD:-}" ]; then
  if [ "${DSTACK_DOCKER_REGISTRY:-}" != ghcr.io ] || [ -z "${DSTACK_DOCKER_USERNAME:-}" ] || [ -z "${DSTACK_DOCKER_PASSWORD:-}" ]; then
    malibu_fail "registry login needs DSTACK_DOCKER_REGISTRY=ghcr.io, DSTACK_DOCKER_USERNAME and DSTACK_DOCKER_PASSWORD"
  fi
  # The dstack 0.6 rootfs is read-only, so docker login cannot create
  # /root/.docker; keep its config on tmpfs, use it for the pull below, then
  # remove it so the token is not left behind for the containers.
  malibu_docker_config=/tmp/.malibu-docker
  mkdir -p "$malibu_docker_config" || malibu_fail "mkdir $malibu_docker_config"
  chmod 0700 "$malibu_docker_config" || malibu_fail "chmod $malibu_docker_config"
  if printf '%s' "$DSTACK_DOCKER_PASSWORD" | DOCKER_CONFIG="$malibu_docker_config" docker login --username "$DSTACK_DOCKER_USERNAME" --password-stdin ghcr.io >/dev/null; then
    echo "malibu pre-launch: logged in to ghcr.io"
    if DOCKER_CONFIG="$malibu_docker_config" docker compose -f /dstack/docker-compose.yaml pull --quiet; then
      echo "malibu pre-launch: pulled the compose images"
    else
      echo "malibu pre-launch: WARNING: docker compose pull failed; only an image already on this CVM can start" >&2
    fi
  else
    echo "malibu pre-launch: WARNING: docker login ghcr.io failed; only an image already on this CVM can start" >&2
  fi
  DOCKER_CONFIG="$malibu_docker_config" docker logout ghcr.io >/dev/null 2>&1 || true
  rm -rf "$malibu_docker_config"
fi
unset DSTACK_DOCKER_REGISTRY DSTACK_DOCKER_USERNAME DSTACK_DOCKER_PASSWORD malibu_docker_config
"""


def with_registry_login(prelaunch: str) -> str:
    """The registry-login variant of a public-images pre-launch.sh text."""
    return prelaunch.replace(PRELAUNCH_PUBLIC_HEADER, PRELAUNCH_LOGIN_HEADER, 1).replace(
        REGISTRY_LOGIN_ANCHOR, REGISTRY_LOGIN_BLOCK + REGISTRY_LOGIN_ANCHOR, 1
    )


def without_registry_login(prelaunch: str) -> str:
    """Inverse of with_registry_login (unchanged text if it has no login block)."""
    return prelaunch.replace(PRELAUNCH_LOGIN_HEADER, PRELAUNCH_PUBLIC_HEADER, 1).replace(REGISTRY_LOGIN_BLOCK, "", 1)


def has_registry_login(prelaunch: str) -> bool:
    return "docker login" in prelaunch or PRELAUNCH_LOGIN_HEADER in prelaunch or "DSTACK_DOCKER_" in prelaunch


def _env(service: dict[str, Any]) -> dict[str, str]:
    raw = service.get("environment") or {}
    if isinstance(raw, list):
        return {str(i).partition("=")[0]: str(i).partition("=")[2] for i in raw}
    return {str(k): "" if v is None else str(v) for k, v in raw.items()}


def _edge_ip(service: dict[str, Any]) -> Any:
    nets = service.get("networks")
    if not isinstance(nets, dict) or set(nets) != {EDGE}:
        return None
    edge = nets[EDGE]
    if not isinstance(edge, dict) or set(edge) != {"ipv4_address"}:
        return None
    return edge["ipv4_address"]


# --- Caddyfile -----------------------------------------------------------------


def check_ascii(name: str, text: str) -> list[str]:
    """Measured text must be printable ASCII plus newline (one reading for every parser)."""
    bad = NON_ASCII_RE.search(text)
    if bad:
        line = text.count("\n", 0, bad.start()) + 1
        return [f"{name}: only printable ASCII and newlines are allowed, found {bad.group()!r} on line {line}"]
    return []


def parse_caddyfile(text: str) -> list[tuple[list[str], Any]]:
    """Return [(tokens, children|None)] for the subset of Caddyfile syntax this
    deployment uses, read the way Caddy's lexer reads it: lines end only at
    newline, `#` comments only as whole lines; quotes, backticks, heredocs and
    backslash continuations are refused."""
    if NON_ASCII_RE.search(text):
        raise ValueError("only printable ASCII and newlines are allowed")
    root: list[tuple[list[str], Any]] = []
    stack = [root]
    for raw in text.split("\n"):
        line = raw.strip(" ")
        if not line or line.startswith("#"):
            continue
        for ch in ('"', "`", "\\", "<<", "#"):
            if ch in line:
                raise ValueError(f"{ch!r} is not allowed in a Caddyfile directive line: {line!r}")
        if line == "}":
            if len(stack) == 1:
                raise ValueError("unbalanced '}' in Caddyfile")
            stack.pop()
            continue
        tokens = line.split()
        if tokens[-1] == "{":
            children: list[tuple[list[str], Any]] = []
            stack[-1].append((tokens[:-1], children))
            stack.append(children)
        else:
            if "{" in tokens[:-1] or "}" in tokens:
                raise ValueError(f"unsupported Caddyfile line: {line!r}")
            stack[-1].append((tokens, None))
    if len(stack) != 1:
        raise ValueError("unbalanced '{' in Caddyfile")
    return root


def _walk(nodes: list[tuple[list[str], Any]]):
    for tokens, children in nodes:
        yield tokens, children
        if children:
            yield from _walk(children)


def check_caddyfile(text: str) -> list[str]:
    errors: list[str] = []
    try:
        tree = parse_caddyfile(text)
    except ValueError as exc:
        return [f"Caddyfile: {exc}"]
    counts: dict[str, int] = {}
    for tokens, body in _walk(tree):
        if not tokens:
            continue
        counts[tokens[0]] = counts.get(tokens[0], 0) + 1
        if tokens[0] == "log" and (tokens != ["log"] or body != [(["output", "discard"], None)]):
            errors.append("Caddyfile: every `log` must be exactly `log { output discard }` (no named loggers)")
        if tokens[0] == "trusted_proxies":
            errors.append("Caddyfile: trusted_proxies is not allowed")
        elif tokens[0] == "header_up" and len(tokens) > 1 and tokens[1].startswith(("+", "-", ">")):
            errors.append(f"Caddyfile: header_up {tokens[1]} is not allowed (set headers, do not append)")
        elif tokens[0] not in CADDY_DIRECTIVES and not tokens[0].startswith("http://"):
            errors.append(f"Caddyfile: directive {tokens[0]!r} is not allowed (no route/handle/request_header/import)")
    for directive, want in CADDY_DIRECTIVE_COUNTS.items():
        if counts.get(directive, 0) != want:
            errors.append(f"Caddyfile: `{directive}` must appear exactly {want} time(s), found {counts.get(directive, 0)}")
    globals_ = [c for t, c in tree if t == [] and c is not None]
    sites = [(t, c) for t, c in tree if t]
    if len(globals_) != 1:
        errors.append("Caddyfile: exactly one global options block is required")
    if len(sites) != 1 or sites[0][0] != [f"http://:{PUBLISHED_PORT}"]:
        errors.append(f"Caddyfile: exactly one site block `http://:{PUBLISHED_PORT}` is required")
    if globals_:
        g = globals_[0]
        if (["admin", "off"], None) not in g:
            errors.append("Caddyfile: `admin off` is required in the global block")
        if (["auto_https", "off"], None) not in g:
            errors.append("Caddyfile: `auto_https off` is required in the global block")
        if (["grace_period", CADDY_GRACE_PERIOD], None) not in g:
            errors.append(f"Caddyfile: `grace_period {CADDY_GRACE_PERIOD}` is required in the global block")
        servers = [c for t, c in g if t and t[0] == "servers"]
        ok = False
        if len(servers) == 1 and [t for t, c in g if t and t[0] == "servers"][0] == ["servers", f":{PUBLISHED_PORT}"]:
            for t, lw in servers[0]:
                if t == ["listener_wrappers"] and lw is not None:
                    pps = [c for tt, c in lw if tt == ["proxy_protocol"] and c is not None]
                    if len(pps) == 1 and (["fallback_policy", "require"], None) in pps[0]:
                        ok = True
        if not ok:
            errors.append(
                f"Caddyfile: `servers :{PUBLISHED_PORT}` must wrap listeners in proxy_protocol "
                "with `fallback_policy require`"
            )
    if len(sites) == 1:
        rps = [(t, c) for t, c in sites[0][1] or [] if t and t[0] == "reverse_proxy"]
        want = ["reverse_proxy", f"{NETNS_IP}:{GATEWAY_PORT}"]
        if len(rps) != 1 or rps[0][0] != want or rps[0][1] is None:
            errors.append(f"Caddyfile: exactly one `{' '.join(want)} {{...}}` is required")
        else:
            body = rps[0][1]
            for header in ("X-Forwarded-For", "X-Real-IP"):
                lines = [t for t, _ in body if t[:1] == ["header_up"] and len(t) > 1 and t[1].lower() == header.lower()]
                if lines != [["header_up", header, "{remote_host}"]]:
                    errors.append(f"Caddyfile: reverse_proxy must contain exactly `header_up {header} {{remote_host}}`")
            proto = [t for t, _ in body if t[:2] == ["header_up", "X-Forwarded-Proto"]]
            if proto != [["header_up", "X-Forwarded-Proto", "https"]]:
                errors.append("Caddyfile: reverse_proxy must contain exactly `header_up X-Forwarded-Proto https`")
        logs = [c for t, c in sites[0][1] or [] if t and t[0] == "log"]
        if logs != [[(["output", "discard"], None)]]:
            errors.append("Caddyfile: the site must hold exactly `log { output discard }` (no access logs)")
    return errors


# --- gateway config --------------------------------------------------------------


def _secret_fields(node: Any, path: str = ""):
    if isinstance(node, dict):
        for key, value in node.items():
            sub = f"{path}.{key}" if path else str(key)
            if SECRET_FIELD_RE.search(str(key)) and not isinstance(value, (dict, list)):
                yield sub, value
            yield from _secret_fields(value, sub)
    elif isinstance(node, list):
        for i, value in enumerate(node):
            yield from _secret_fields(value, f"{path}[{i}]")


def _key_paths(node: Any, path: str = ""):
    if isinstance(node, dict):
        for key, value in node.items():
            sub = f"{path}.{key}" if path else str(key)
            yield sub
            yield from _key_paths(value, sub)
    elif isinstance(node, list):
        for value in node:
            yield from _key_paths(value, path + "[]")


def check_gateway_config(text: str) -> list[str]:
    if check_ascii("gateway config template", text):
        return check_ascii("gateway config template", text)
    try:
        cfg = yaml.safe_load(text) or {}
    except yaml.YAMLError as exc:
        return [f"gateway config: invalid YAML: {exc}"]
    errors: list[str] = []
    paths = set(_key_paths(cfg))
    for extra in sorted(paths - GATEWAY_CONFIG_KEYS):
        errors.append(f"gateway config: key {extra!r} is not allowed")
    for missing in sorted(GATEWAY_CONFIG_KEYS - paths):
        errors.append(f"gateway config: key {missing!r} is required")
    for name, keys in GATEWAY_PLACEHOLDER_PATHS.items():
        token = f"@@{name}@@"
        if text.count(token) != 1:
            errors.append(f"gateway config: {token} must appear exactly once, found {text.count(token)}")
        elif _dig_any(cfg, keys) != token:
            errors.append(f"gateway config: {token} must be the whole value of {'.'.join(map(str, keys))}")
    found = set(re.findall(r"@@([A-Za-z0-9_]+)@@", text))
    for name in sorted(found - set(GATEWAY_PLACEHOLDER_PATHS)):
        errors.append(f"gateway config: unknown placeholder @@{name}@@")
    g = lambda *keys: _dig(cfg, keys)  # noqa: E731
    if g("proxy", "trusted_cidrs") != [f"{CADDY_IP}/32"]:
        errors.append(f"gateway config: proxy.trusted_cidrs must be exactly [{CADDY_IP}/32]")
    if g("listen", "bind_address") != NETNS_IP or g("listen", "port") != GATEWAY_PORT:
        errors.append(f"gateway config: listen must be {NETNS_IP}:{GATEWAY_PORT}")
    if g("auth", "github_oauth_enabled") is not False:
        errors.append("gateway config: auth.github_oauth_enabled must be false")
    if g("auth", "wallet_sessions", "enabled") is not False:
        errors.append("gateway config: auth.wallet_sessions.enabled must be false")
    if g("features", "instant_signup", "enabled") is not False:
        errors.append("gateway config: features.instant_signup.enabled must be false")
    if g("kill_switch", "instant_signup_off") is not True:
        errors.append("gateway config: kill_switch.instant_signup_off must be true")
    if g("kill_switch", "demo_only") is not True:
        errors.append("gateway config: kill_switch.demo_only must be true (demo sessions paused)")
    if g("features", "ehbp", "enabled") is not True:
        errors.append("gateway config: features.ehbp.enabled must be true")
    if g("router_backend", "enabled") is not True:
        errors.append("gateway config: router_backend.enabled must be true")
    models = g("router_backend", "models") or []
    if len(models) != 1:
        errors.append("gateway config: router_backend.models must hold exactly one model")
    for i, model in enumerate(models):
        if model.get("ehbp_enabled") is not True:
            errors.append(f"gateway config: models[{i}].ehbp_enabled must be true")
        if model.get("ehbp_upstream_url") != f"http://{TEE_ROUTER_LISTEN}":
            errors.append(f"gateway config: models[{i}].ehbp_upstream_url must be http://{TEE_ROUTER_LISTEN}")
        if model.get("base_url") or model.get("upstreams"):
            errors.append(f"gateway config: models[{i}] must not set base_url/upstreams")
    for keys, want in GATEWAY_PINNED_VALUES.items():
        got = g(*keys)
        if type(got) is not type(want) or got != want:
            errors.append(f"gateway config: {'.'.join(keys)} must be {want!r}")
    for field, value in _secret_fields(cfg):
        if not re.fullmatch(r"env:[A-Z][A-Z0-9_]*", str(value)):
            errors.append(f"gateway config: {field} must be an env:NAME reference")
    return errors


def _dig_any(node: Any, keys: tuple[Any, ...]) -> Any:
    for key in keys:
        if isinstance(key, int):
            if not isinstance(node, list) or len(node) <= key:
                return None
        elif not isinstance(node, dict):
            return None
        node = node[key] if isinstance(key, int) else node.get(key)
    return node


def _dig(node: Any, keys: tuple[str, ...]) -> Any:
    for key in keys:
        if not isinstance(node, dict):
            return None
        node = node.get(key)
    return node


# --- main check ----------------------------------------------------------------


def _typed(value: Any) -> Any:
    """Structure with exact types, so 1 != True and 8080 != 8080.0."""
    if isinstance(value, dict):
        return ("dict", tuple(sorted((k, _typed(v)) for k, v in value.items())))
    if isinstance(value, list):
        return ("list", tuple(_typed(v) for v in value))
    return (type(value).__name__, value)


def read_regular(path: Path) -> bytes:
    """Bytes of a regular file; a symlink (or anything else) is refused, never followed."""
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    except OSError as exc:
        raise SystemExit(f"check_tee_compose: {path}: must be a regular file, not a symlink ({exc.strerror})") from None
    with os.fdopen(fd, "rb") as fh:
        if not stat.S_ISREG(os.fstat(fh.fileno()).st_mode):
            raise SystemExit(f"check_tee_compose: {path}: must be a regular file")
        return fh.read()


def read_strict(path: Path) -> tuple[str, list[str]]:
    """UTF-8 text with no carriage returns (a measured file must have one byte form)."""
    data = read_regular(path)
    errors = [f"{path.name}: carriage return (\\r) is not allowed"] if b"\r" in data else []
    if re.search(rb"[^\x20-\x7e\n\r]", data):
        errors.append(f"{path.name}: only printable ASCII and newlines are allowed")
    try:
        return data.decode("utf-8"), errors
    except UnicodeDecodeError as exc:
        return data.decode("utf-8", "replace"), errors + [f"{path.name}: not UTF-8 ({exc})"]


def check_pinned_inputs(readme: str, dockerfiles: list[str], buildkit: str) -> list[str]:
    """README "Pinned inputs:" lists exactly the pinned base images, third-party images and BuildKit."""
    want = set()
    for text in dockerfiles:
        want |= {m.group(1)[: m.group(1).index("@sha256:") + 16] for m in re.finditer(r"^FROM (\S+@sha256:[0-9a-f]{64})", text, re.M)}
    refs = [*THIRD_PARTY_IMAGES.values(), *(line.strip() for line in buildkit.splitlines() if line.strip() and not line.startswith("#"))]
    want |= {ref[: ref.index("@sha256:") + 16] for ref in refs}
    m = re.search(r"\nPinned inputs:\n\n((?:- .*\n)+)", readme)
    section = m.group(1) if m else ""
    got = set(re.findall(r"^- (?:BuildKit )?`([^`\s]+@sha256:[0-9a-f]{8})…`", section, re.M))
    if got != want:
        return [f"README: \"Pinned inputs\" must list exactly {sorted(want)}, found {sorted(got)}"]
    return []


def canonical_compose_text(compose_text: str, profile: bytes) -> str:
    """The compose file in CANONICAL_COMPOSE form (pins -> <PIN>, profile hash -> token)."""
    for pattern, _count in PIN_PATTERNS:
        compose_text = pattern.sub(lambda m: m.group(1) + PIN_TOKEN, compose_text)
    return compose_text.replace(hashlib.sha256(profile).hexdigest(), PROFILE_SHA_TOKEN)


def expected_outputs(profile: bytes) -> dict[str, str]:
    """What a seccomp-profile change must paste (`--print-expected`)."""
    sha = hashlib.sha256(profile).hexdigest()
    return {
        "pre-launch": expected_prelaunch(profile),
        "hash": (
            f"profile sha256: {sha}\n"
            f"deploy/tee/docker-compose.staging.yaml:      TEE_ROUTER_CONFINEMENT_HASH: {sha}\n"
            f"deploy/tee/README.md: ... checks its sha256 (`{sha}`) ...\n"
        ),
    }


def check(
    compose: dict[str, Any],
    compose_text: str,
    overlay: dict[str, Any],
    phala: dict[str, Any],
    prelaunch: str,
    profile: bytes,
    require_pinned: bool = False,
    canonical_compose: str | None = None,
    canonical_prelaunch: str | None = None,
    canonical_phala: dict[str, Any] | None = None,
    readme: str | None = None,
    allow_registry_login: bool = False,
) -> list[str]:
    errors: list[str] = []
    profile_sha = hashlib.sha256(profile).hexdigest()
    if has_registry_login(prelaunch):
        stripped = without_registry_login(prelaunch)
        if not allow_registry_login:
            errors.append("pre-launch.sh: registry login is only allowed while docker-compose.prod.yaml is in "
                          "attested-upstream mode")
        elif with_registry_login(stripped) != prelaunch or has_registry_login(stripped):
            errors.append("pre-launch.sh: the registry login must be exactly REGISTRY_LOGIN_BLOCK and "
                          "PRELAUNCH_LOGIN_HEADER (scripts/check_tee_compose.py)")
        prelaunch = stripped
    elif allow_registry_login:
        errors.append("pre-launch.sh: docker-compose.prod.yaml is in attested-upstream mode, so the registry login is "
                      "required (--print-expected pre-launch-registry-login)")
    canonical_compose = CANONICAL_COMPOSE if canonical_compose is None else canonical_compose
    canonical_prelaunch = CANONICAL_PRELAUNCH if canonical_prelaunch is None else canonical_prelaunch
    canonical_phala = CANONICAL_PHALA if canonical_phala is None else canonical_phala

    # --- layer 1: canonical texts ------------------------------------------------
    normalized = compose_text
    for pattern, count in PIN_PATTERNS:
        normalized, n = pattern.subn(lambda m: m.group(1) + PIN_TOKEN, normalized)
        if n != count:
            errors.append(f"compose: pin field {pattern.pattern!r} must match {count} line(s), found {n}")
    errors += _text_diff("docker-compose.staging.yaml", canonical_compose.replace(PROFILE_SHA_TOKEN, profile_sha), normalized)
    want_prelaunch = canonical_prelaunch.replace(PROFILE_JSON_TOKEN, profile.decode()).replace(PROFILE_SHA_TOKEN, profile_sha)
    errors += _text_diff("pre-launch.sh", want_prelaunch, prelaunch)
    if _typed(phala) != _typed(canonical_phala):
        errors.append("phala.toml: differs from CANONICAL_PHALA in scripts/check_tee_compose.py (values or TOML types)")
    for name, text in (("docker-compose.staging.yaml", compose_text), ("pre-launch.sh", prelaunch)):
        if "\r" in text:
            errors.append(f"{name}: carriage return (\\r) is not allowed")
    errors += check_ascii("docker-compose.staging.yaml", compose_text)
    errors += check_ascii("pre-launch.sh", prelaunch)
    errors += check_dollars(compose_text)
    if readme is not None:
        errors += check_readme(readme, compose_text, profile)

    # --- layer 2: invariants -----------------------------------------------------

    if compose.get("name") != PROJECT_NAME:
        errors.append(f"compose: top-level name must be {PROJECT_NAME!r}")
    extra_top = set(compose) - TOP_LEVEL_KEYS
    if extra_top:
        errors.append(f"top-level keys not allowed: {sorted(extra_top)} (no configs/secrets/include)")
    pin_state = compose.get("x-malibu-pin-state")
    if pin_state not in ("pinned", "unpinned"):
        errors.append("x-malibu-pin-state must be `pinned` or `unpinned`")
    pinned = pin_state == "pinned" or require_pinned
    if require_pinned and pin_state != "pinned":
        errors.append("x-malibu-pin-state must be `pinned` (--require-pinned)")

    services: dict[str, Any] = compose.get("services") or {}
    if set(services) != set(ALLOWED_KEYS):
        errors.append(f"services must be exactly {sorted(ALLOWED_KEYS)}, found {sorted(services)}")
        return errors

    for name, svc in services.items():
        unknown = set(svc) - ALLOWED_KEYS[name]
        if unknown:
            errors.append(f"{name}: keys not allowed: {sorted(unknown)}")
        image = str(svc.get("image", ""))
        malibu = f"ghcr.io/{MALIBU_OWNER}/malibu-core-{name}@sha256:"
        if "$" in image:
            errors.append(f"{name}: image must not be templated")
        elif name in THIRD_PARTY_IMAGES and image != THIRD_PARTY_IMAGES[name]:
            errors.append(f"{name}: image must be exactly {THIRD_PARTY_IMAGES[name]}")
        elif name in SAME_IMAGE_AS:
            if image != str(services[SAME_IMAGE_AS[name]].get("image", "")):
                errors.append(f"{name}: image must equal the {SAME_IMAGE_AS[name]} image (one pin)")
        elif name not in THIRD_PARTY_IMAGES and not image.startswith(malibu):
            errors.append(f"{name}: image must be {malibu}<digest> (registry and owner are fixed)")
        if svc.get("depends_on") != EXPECTED_DEPENDS_ON[name]:
            errors.append(f"{name}: depends_on must be exactly {EXPECTED_DEPENDS_ON[name]}")
        if svc.get("read_only") is not True:
            errors.append(f"{name}: read_only must be true")
        if svc.get("cap_drop") != ["ALL"]:
            errors.append(f"{name}: cap_drop must be [ALL]")
        want_cap_add = ["NET_BIND_SERVICE"] if name == "caddy" else None
        if svc.get("cap_add") != want_cap_add:
            errors.append(f"{name}: cap_add must be {want_cap_add}")
        if svc.get("security_opt") != EXPECTED_SECURITY_OPT[name]:
            errors.append(f"{name}: security_opt must be exactly {EXPECTED_SECURITY_OPT[name]}")
        if svc.get("ipc") != "private":
            errors.append(f"{name}: ipc must be private")
        pids = svc.get("pids_limit")
        if not isinstance(pids, int) or isinstance(pids, bool) or not 0 < pids <= 512:
            errors.append(f"{name}: pids_limit must be an integer in 1..512")
        if svc.get("ulimits") != EXPECTED_ULIMITS[name]:
            errors.append(f"{name}: ulimits must be exactly {EXPECTED_ULIMITS[name]}")
        if svc.get("logging") != {"driver": "none"}:
            errors.append(f"{name}: logging must be exactly driver none")
        if svc.get("restart", "unless-stopped") != EXPECTED_RESTART.get(name, "unless-stopped"):
            errors.append(f"{name}: restart must be {EXPECTED_RESTART.get(name, 'unless-stopped')!r}")
        if (svc.get("volumes") or []) != EXPECTED_MOUNTS[name]:
            errors.append(f"{name}: mounts must be exactly {EXPECTED_MOUNTS[name]}")
        if (svc.get("tmpfs") or []) != EXPECTED_TMPFS[name]:
            errors.append(f"{name}: tmpfs must be exactly {EXPECTED_TMPFS[name]}")
        if svc.get("network_mode") != EXPECTED_NETWORK_MODE[name]:
            errors.append(f"{name}: network_mode must be {EXPECTED_NETWORK_MODE[name]}")
        if name in EXPECTED_EDGE_IP and _edge_ip(svc) != EXPECTED_EDGE_IP[name]:
            errors.append(f"{name}: must be on network {EDGE} only, at {EXPECTED_EDGE_IP[name]}")
        if name in EXPECTED_COMMAND and svc.get("command") != EXPECTED_COMMAND[name]:
            errors.append(f"{name}: command must be exactly {EXPECTED_COMMAND[name]}")
        want_ports = [f"{PUBLISHED_PORT}:{PUBLISHED_PORT}"] if name == "caddy" else []
        if (svc.get("ports") or []) != want_ports:
            errors.append(f"{name}: ports must be exactly {want_ports}")
        for key, value in _env(svc).items():
            if "${" in value and ((name == "db-import" and key in DB_IMPORT_OPTIONAL_ENV)
                                  or (name == "gateway" and key in GATEWAY_OPTIONAL_ENV)):
                m = OPTIONAL_REF_RE.match(value)
                if not m or m.group("name") != key:
                    errors.append(f"{name}: environment {key} must be ${{{key}:-}} (optional, empty default)")
            elif "${" in value:
                m = REQUIRED_REF_RE.match(value)
                if not m or m.group("name") != key:
                    errors.append(f"{name}: environment {key} must be ${{{key}:?...}} (required, no defaults)")
            elif name == "db-import" and key in DB_IMPORT_OPTIONAL_ENV:
                errors.append(f"{name}: environment {key} must be a ${{{key}:-}} reference, not a literal")
            elif SECRET_ENV_RE.search(key) and key not in TEE_ROUTER_HASH_ENV:
                errors.append(f"{name}: environment {key} must be a ${{{key}:?...}} reference, not a literal")

    if services["caddy"].get("user") != "65532:65532":
        errors.append("caddy: user must be 65532:65532")
    if _env(services["caddy"]) != CADDY_ENV:
        errors.append(f"caddy: environment must be exactly {CADDY_ENV}")
    gw_env = _env(services["gateway"])
    if set(gw_env) != GATEWAY_ENV:
        errors.append(f"gateway: environment must be exactly {sorted(GATEWAY_ENV)}")
    for key, want in GATEWAY_LITERAL_ENV.items():
        if gw_env.get(key) != want:
            errors.append(f"gateway: {key} must be {want!r}")
    for name in STOP_GRACE_SERVICES:
        if services[name].get("stop_grace_period") != STOP_GRACE_PERIOD:
            errors.append(f"{name}: stop_grace_period must be {STOP_GRACE_PERIOD!r}")

    # --- db-import ----------------------------------------------------------------
    di_env = _env(services["db-import"])
    if set(di_env) != DB_IMPORT_ENV:
        errors.append(f"db-import: environment must be exactly {sorted(DB_IMPORT_ENV)}")
    for key in sorted(DB_IMPORT_OPTIONAL_ENV):
        if di_env.get(key) != f"${{{key}:-}}":
            errors.append(f"db-import: {key} must be exactly ${{{key}:-}} (optional, empty default)")

    # --- tee-router -------------------------------------------------------------
    tr_env = _env(services["tee-router"])
    if set(tr_env) != TEE_ROUTER_ENV:
        errors.append(f"tee-router: environment must be exactly {sorted(TEE_ROUTER_ENV)}")
    for key, want in TEE_ROUTER_LITERAL_ENV.items():
        if tr_env.get(key) != want:
            errors.append(f"tee-router: {key} must be {want!r}")
    for key in TEE_ROUTER_REF_ENV:
        if not REQUIRED_REF_RE.match(tr_env.get(key, "")):
            errors.append(f"tee-router: {key} must be a required ${{VAR}} reference")
    if tr_env.get("TEE_ROUTER_CONFINEMENT_HASH") != profile_sha:
        errors.append(f"tee-router: TEE_ROUTER_CONFINEMENT_HASH must be sha256 of the seccomp profile ({profile_sha})")

    # --- pin fields ------------------------------------------------------------------
    errors += check_pin_values(compose_text, services, pinned)
    if compose.get("volumes") != EXPECTED_TOP_VOLUMES:
        errors.append(f"top-level volumes must be exactly {EXPECTED_TOP_VOLUMES} (no driver_opts)")
    if compose.get("networks") != EXPECTED_NETWORKS:
        errors.append(f"top-level networks must be exactly {EXPECTED_NETWORKS}")

    # --- overlay consistency ------------------------------------------------------
    for overlay_name, name in OVERLAY_SERVICES.items():
        want = (overlay.get("services") or {}).get(overlay_name)
        if want is None:
            errors.append(f"overlay service {overlay_name!r} missing")
            continue
        for key, value in want.items():
            if key in OVERLAY_EXEMPT_KEYS:
                continue
            if services[name].get(key) != value:
                errors.append(f"{name}: {key} must match overlay {overlay_name} ({value!r})")
    tr_overlay = ((overlay.get("services") or {}).get("tee-router") or {}).get("security_opt") or []
    if "seccomp:./security/confinement/gateway-tee.seccomp.json" not in tr_overlay:
        errors.append("overlay tee-router no longer uses gateway-tee.seccomp.json; update the staging profile")

    # --- templates and config-init ------------------------------------------------
    templates = compose.get("x-malibu-templates") or {}
    if set(templates) != {"gateway_yaml", "caddyfile"}:
        errors.append("x-malibu-templates must hold exactly gateway_yaml and caddyfile")
    for key, text in templates.items():
        if "$" in str(text):
            errors.append(f"x-malibu-templates.{key} must not contain `$` (no interpolation in measured templates)")
    ci = services["config-init"]
    ci_env = _env(ci)
    if ci_env.get("GATEWAY_YAML_TEMPLATE") != templates.get("gateway_yaml") or ci_env.get(
        "CADDYFILE_TEMPLATE"
    ) != templates.get("caddyfile"):
        errors.append("config-init: GATEWAY_YAML_TEMPLATE/CADDYFILE_TEMPLATE must be the x-malibu-templates anchors")
    gw_template = str(templates.get("gateway_yaml", ""))
    placeholders = set(re.findall(r"@@([A-Z0-9_]+)@@", gw_template))
    if placeholders != URL_PLACEHOLDERS | MODEL_PLACEHOLDERS:
        errors.append(f"gateway template placeholders must be exactly {sorted(URL_PLACEHOLDERS | MODEL_PLACEHOLDERS)}")
    if set(ci_env) != {"GATEWAY_YAML_TEMPLATE", "CADDYFILE_TEMPLATE"} | URL_PLACEHOLDERS | MODEL_PLACEHOLDERS:
        errors.append("config-init: environment must be exactly the two templates and the placeholder values")
    if ci.get("entrypoint") != ["/bin/sh", "-c"]:
        errors.append("config-init: entrypoint must be [/bin/sh, -c]")
    cmd = ci.get("command")
    script = cmd[0] if isinstance(cmd, list) and len(cmd) == 1 else ""
    script_lines = [line.strip() for line in str(script).splitlines()]
    required_lines = [
        "set -eu",
        URL_RE_LINE,
        MODEL_RE_LINE,
        "cr=\"$$(printf '\\r')\"",
        'case "$$2" in *"$$nl"* | *"$$cr"*) fail "$$1 must be a single line" ;; esac',
        "printf '%s\\n' \"$$2\" | grep -Eq \"$$3\" || fail \"$$1 does not match $$3\"",
        "if grep -q '@@' \"$$out/.gateway.yaml.tmp\"; then fail \"unrendered placeholder in gateway.yaml\"; fi",
    ]
    for want in required_lines:
        if want not in script_lines:
            errors.append(f"config-init: script must contain `{want}`")
    for ph in sorted(URL_PLACEHOLDERS | MODEL_PLACEHOLDERS):
        regex = "url_re" if ph in URL_PLACEHOLDERS else "model_re"
        check_line = 'check ' + ph + ' "$${' + ph + ':-}" "$$' + regex + '"'
        sed_line = '-e "s|@@' + ph + "@@|$$" + ph + '|g" \\'
        if check_line not in script_lines:
            errors.append(f"config-init: {ph} must be validated with `{check_line}`")
        if sed_line not in script_lines:
            errors.append(f"config-init: {ph} must be substituted with `{sed_line}`")
        elif check_line in script_lines and script_lines.index(sed_line) < script_lines.index(check_line):
            errors.append(f"config-init: {ph} is substituted before it is validated")
    if script != expected_config_init_script():
        errors += _text_diff("config-init script (layer 2)", expected_config_init_script(), str(script))
    errors += check_gateway_config(gw_template)
    errors += check_caddyfile(str(templates.get("caddyfile", "")))

    # --- phala.toml -----------------------------------------------------------------
    allowed_phala = {"compose_file", "env_file", "public_logs", "public_sysinfo", "public_tcbinfo", "secure_time", "port_policy"}
    if set(phala) - allowed_phala:
        errors.append(f"phala.toml: keys not allowed: {sorted(set(phala) - allowed_phala)}")
    if phala.get("compose_file") != "docker-compose.staging.yaml":
        errors.append("phala.toml: compose_file must be docker-compose.staging.yaml")
    if phala.get("public_logs") is not False:
        errors.append("phala.toml: public_logs must be false")
    if phala.get("public_sysinfo") is not False:
        errors.append("phala.toml: public_sysinfo must be false")
    if phala.get("public_tcbinfo") is not True:
        errors.append("phala.toml: public_tcbinfo must be true (verifiers fetch tcb_info)")
    if phala.get("secure_time") is not True:
        errors.append("phala.toml: secure_time must be true")
    policy = phala.get("port_policy") or {}
    entries = policy.get("ports") if isinstance(policy, dict) else None
    ports = []
    for e in entries if isinstance(entries, list) else []:
        if (not isinstance(e, dict) or set(e) - {"port", "pp"} or type(e.get("port")) is not int
                or ("pp" in e and type(e["pp"]) is not bool)):
            errors.append(f"phala.toml: port_policy entry {e!r} must be {{port = <int>, pp = <bool>}}")
            continue
        ports.append((e["port"], e.get("pp", False)))
    if (not isinstance(policy, dict) or set(policy) != {"restrict_mode", "ports"} or policy.get("restrict_mode") is not True
            or sorted(ports) != [(PUBLISHED_PORT, True), (8090, False)]):
        errors.append(f"phala.toml: port_policy must be restrict_mode=true, ports {PUBLISHED_PORT} (pp) and 8090")

    # --- pre-launch.sh ------------------------------------------------------------
    begin, end = prelaunch.find(PRELAUNCH_BEGIN), prelaunch.find(PRELAUNCH_END)
    embedded = prelaunch[begin + len(PRELAUNCH_BEGIN) : end + 1].encode() if 0 <= begin < end else b""
    if embedded != profile:
        errors.append("pre-launch.sh: embedded seccomp profile differs from security/confinement/gateway-tee.seccomp.json")
    if prelaunch != expected_prelaunch(profile):
        errors += _text_diff("pre-launch.sh (layer 2)", expected_prelaunch(profile), prelaunch)
    if prelaunch.count("MALIBU_SECCOMP_PROFILE_EOF") != 2:
        errors.append("pre-launch.sh: exactly one MALIBU_SECCOMP_PROFILE_EOF heredoc is allowed")
    if f"\nmalibu_want={profile_sha}\n" not in prelaunch:
        errors.append(f"pre-launch.sh: malibu_want= must be {profile_sha}")
    path_lines = (f"\nmalibu_dir={Path(SECCOMP_PATH).parent}\n", f'\nmalibu_profile="$malibu_dir/{Path(SECCOMP_PATH).name}"\n')
    if not all(line in prelaunch for line in path_lines):
        errors.append(f"pre-launch.sh: must install the profile at {SECCOMP_PATH}")
    if re.search(r"\|\|\s*(true|:)(\s|;|$)|set \+e", prelaunch):
        errors.append("pre-launch.sh: failures must not be ignored (`|| true`, `|| :`, `set +e`)")
    return errors




# --- pin values ------------------------------------------------------------------


def check_pin_values(compose_text: str, services: dict[str, Any], pinned: bool, attested: bool = False) -> list[str]:
    """unpinned: every pin field is the literal `<pin>`; pinned: every one is hex.

    attested (prod only): tee-router runs the private attested image, so only
    the gateway carries the public build's source and inputs lines."""
    errors: list[str] = []
    builds = 1 if attested else 2
    fields = {
        "gateway image digest": [str(services["gateway"].get("image", "")).partition("@sha256:")[2]],
        "tee-router image digest": [str(services["tee-router"].get("image", "")).partition("@sha256:")[2]],
        "TEE_ROUTER_BINARY_ZDR_PROOF_SHA256": [_env(services["tee-router"]).get("TEE_ROUTER_BINARY_ZDR_PROOF_SHA256", "")],
        "image-inputs-id": re.findall(r"^    # image-inputs-id: (\S+)$", compose_text, re.M),
        "image-source-commit": re.findall(r"^    # image-source-commit: (\S+)$", compose_text, re.M),
    }
    if len(fields["image-inputs-id"]) != builds:
        errors.append("compose: each public Malibu image needs `# image-inputs-id: <pin|64 hex>` above it")
    if len(fields["image-source-commit"]) != builds:
        errors.append("compose: each public Malibu image needs `# image-source-commit: <pin|40 hex>` above it")
    for label, values in fields.items():
        hex_re = COMMIT_RE if label == "image-source-commit" else HEX64_RE
        for value in values:
            if pinned and not hex_re.match(value):
                errors.append(f"compose: {label} must be {'40' if hex_re is COMMIT_RE else '64'} hex while pinned, found {value!r}")
            elif not pinned and value != "<pin>":
                errors.append(f"compose: {label} must be the literal <pin> while unpinned, found {value!r}")
    if len(set(fields["image-inputs-id"])) > 1:
        errors.append("compose: both `# image-inputs-id:` lines must be equal (one build)")
    if len(set(fields["image-source-commit"])) > 1:
        errors.append("compose: both `# image-source-commit:` lines must be equal (one build)")
    return errors


# --- layer 2: texts regenerated from parts -----------------------------------------


def expected_config_init_script() -> str:
    """The config-init script, rebuilt from the placeholder table and regexes."""
    lines = [
        "set -eu",
        "umask 022",
        "nl='",
        "'",
        "cr=\"$$(printf '\\r')\"",
        URL_RE_LINE,
        MODEL_RE_LINE,
        'fail() { echo "config-init: $$1" >&2; exit 1; }',
        "check() {",
        '  case "$$2" in *"$$nl"* | *"$$cr"*) fail "$$1 must be a single line" ;; esac',
        "  printf '%s\\n' \"$$2\" | grep -Eq \"$$3\" || fail \"$$1 does not match $$3\"",
        "}",
    ]
    names = list(GATEWAY_PLACEHOLDER_PATHS)
    for name in names:
        regex = "url_re" if name in URL_PLACEHOLDERS else "model_re"
        lines.append(f'check {name} "$${{{name}:-}}" "$${regex}"')
    lines.append('out="$${CONFIG_OUT_DIR:-/out}"')
    lines.append("printf '%s\\n' \"$$GATEWAY_YAML_TEMPLATE\" | sed \\")
    for name in names:
        lines.append(f'  -e "s|@@{name}@@|$${name}|g" \\')
    tmp_gw, tmp_caddy = '"$$out/.gateway.yaml.tmp"', '"$$out/.Caddyfile.tmp"'
    lines += [
        f"  > {tmp_gw}",
        f"if grep -q '@@' {tmp_gw}; then fail \"unrendered placeholder in gateway.yaml\"; fi",
        f"printf '%s\\n' \"$$CADDYFILE_TEMPLATE\" > {tmp_caddy}",
        f"chmod 0444 {tmp_gw} {tmp_caddy}",
        f'mv -f {tmp_gw} "$$out/gateway.yaml"',
        f'mv -f {tmp_caddy} "$$out/Caddyfile"',
        'echo "config-init: rendered gateway.yaml and Caddyfile"',
    ]
    return "\n".join(lines) + "\n"


PRELAUNCH_HEADER = """\
# shellcheck shell=bash
# Malibu TEE staging pre-launch script (deploy/tee/README.md).
#
# Deployed with `phala deploy --pre-launch-script pre-launch.sh`; the text is
# stored as app-compose.json `pre_launch_script`, so it is part of the measured
# compose_hash. dstack sources it with bash in /dstack before
# `docker compose up`; `exit 1` here stops the launch.
#
# It installs security/confinement/gateway-tee.seccomp.json, embedded below
# byte for byte, at the fixed path that docker-compose.staging.yaml references
# with `security_opt: seccomp:...`, and fails closed at every step unless the
# installed file hashes to the repo profile's sha256 (also
# TEE_ROUTER_CONFINEMENT_HASH). scripts/check_tee_compose.py requires this
# file to equal its canonical text with the profile and hash derived from the
# repo profile.
#
# This replaces the Phala Cloud default pre-launch script (registry login and
# cleanup helpers); the images are public on GHCR, so no login is needed.
"""


def expected_prelaunch(profile: bytes) -> str:
    """pre-launch.sh, rebuilt from SECCOMP_PATH and the profile."""
    sha = hashlib.sha256(profile).hexdigest()
    directory, name = str(Path(SECCOMP_PATH).parent), Path(SECCOMP_PATH).name
    check_sum = lambda what, target: [  # noqa: E731
        f'malibu_sum="$(sha256sum "{target}")" || malibu_fail "sha256sum {target}"',
        'if [ "${malibu_sum%% *}" != "$malibu_want" ]; then',
        *(['  rm -f "$malibu_tmp"'] if target == "$malibu_tmp" else []),
        f'  malibu_fail "{what} profile sha256 ${{malibu_sum%% *}} != $malibu_want"',
        "fi",
    ]
    lines = [
        "malibu_fail() {",
        '  echo "malibu pre-launch: FAILED: $*; refusing to start containers" >&2',
        "  exit 1",
        "}",
        f"malibu_dir={directory}",
        f'malibu_profile="$malibu_dir/{name}"',
        f"malibu_want={sha}",
        'mkdir -p "$malibu_dir" || malibu_fail "mkdir $malibu_dir"',
        f'malibu_tmp="$(mktemp "$malibu_dir/.{name}.XXXXXX")" || malibu_fail "mktemp in $malibu_dir"',
        PRELAUNCH_BEGIN.rstrip("\n"),
        profile.decode().rstrip("\n"),
        PRELAUNCH_END.strip("\n"),
        *check_sum("written", "$malibu_tmp"),
        'chmod 0444 "$malibu_tmp" || malibu_fail "chmod $malibu_tmp"',
        'mv -f "$malibu_tmp" "$malibu_profile" || malibu_fail "mv to $malibu_profile"',
        *check_sum("installed", "$malibu_profile"),
        'echo "malibu pre-launch: installed $malibu_profile ($malibu_want)"',
        "unset -f malibu_fail",
        "unset malibu_dir malibu_profile malibu_want malibu_tmp malibu_sum",
    ]
    return PRELAUNCH_HEADER + "\n".join(lines) + "\n"


# --- README drift ------------------------------------------------------------------


def check_readme(readme: str, compose_text: str, profile: bytes) -> list[str]:
    """deploy/tee/README.md quotes the profile sha256 and the env-name list."""
    errors: list[str] = []
    sha = hashlib.sha256(profile).hexdigest()
    quoted = re.findall(r"checks its sha256\s*\(`([0-9a-f]{64})`\)", readme)
    if quoted != [sha]:
        errors.append(f"README: `checks its sha256 (...)` must quote the seccomp profile sha256 {sha}, found {quoted}")
    # `$${...}` is an escaped dollar (config-init script), not a reference.
    names = set(re.findall(r"(?<!\$)\$\{([A-Z][A-Z0-9_]*):(?:\?|-\})", compose_text))
    m = re.search(r"## Required environment \(names only\)\n(.*?)\n## ", readme, re.S)
    listed = set(re.findall(r"`([A-Z][A-Z0-9_]{2,})`", m.group(1))) if m else set()
    if listed != names:
        errors.append(f"README: Required environment must list exactly {sorted(names)}; differs by {sorted(listed ^ names)}")
    return errors


def _text_diff(label: str, want: str, got: str) -> list[str]:
    if want == got:
        return []
    diff = list(difflib.unified_diff(want.splitlines(), got.splitlines(), "canonical", label, n=0, lineterm=""))
    shown = "; ".join(diff[2:8])
    return [f"{label}: differs from the canonical text in scripts/check_tee_compose.py: {shown}"]


def _config_init_command_lines(compose_text: str) -> set[int]:
    """0-based line numbers of the config-init command script."""
    try:
        root = yaml.compose(compose_text)
    except yaml.YAMLError:
        return set()

    def child(node: Any, key: str) -> Any:
        if isinstance(node, yaml.MappingNode):
            for k, v in node.value:
                if isinstance(k, yaml.ScalarNode) and k.value == key:
                    return v
        return None

    cmd = child(child(child(root, "services"), "config-init"), "command")
    if not isinstance(cmd, yaml.SequenceNode) or len(cmd.value) != 1:
        return set()
    return set(range(cmd.value[0].start_mark.line, cmd.value[0].end_mark.line + 1))


ENV_REF_LINE_RE = re.compile(r"^      (?P<key>[A-Z][A-Z0-9_]*): \$\{(?P<name>[A-Z][A-Z0-9_]*):\?[^}$]*\}$")
OPTIONAL_REF_LINE_RE = re.compile(r"^      (?P<key>[A-Z][A-Z0-9_]*): \$\{(?P<name>[A-Z][A-Z0-9_]*):-\}$")


def _service_lines(compose_text: str, service: str) -> set[int]:
    """0-based line numbers of one service's entry in the compose file."""
    try:
        root = yaml.compose(compose_text)
    except yaml.YAMLError:
        return set()
    services = None
    if isinstance(root, yaml.MappingNode):
        services = next((v for k, v in root.value if isinstance(k, yaml.ScalarNode) and k.value == "services"), None)
    if not isinstance(services, yaml.MappingNode):
        return set()
    for k, v in services.value:
        if isinstance(k, yaml.ScalarNode) and k.value == service:
            return set(range(k.start_mark.line, v.end_mark.line + 1))
    return set()


def _supervisor_command_lines(compose_text: str) -> set[int]:
    """0-based line numbers of caddy's script when its command is exactly PROD_CADDY_COMMAND."""
    try:
        command = yaml.safe_load(compose_text)["services"]["caddy"]["command"]
    except (yaml.YAMLError, KeyError, TypeError):
        return set()
    if command != PROD_CADDY_COMMAND:
        return set()
    lines = [ln.strip() for ln in compose_text.splitlines()]
    script = [ln.strip() for ln in PROD_CADDY_COMMAND[2].splitlines()]
    for start in sorted(_service_lines(compose_text, "caddy")):
        if lines[start:start + len(script)] == script:
            return set(range(start, start + len(script)))
    return set()


def check_dollars(compose_text: str) -> list[str]:
    """`$` only as `$$` in the config-init and caddy supervisor scripts, as `KEY: ${KEY:?...}` env
    values, or as `KEY: ${KEY:-}` for the optional DB_IMPORT_* values inside
    the db-import service."""
    errors: list[str] = []
    script_lines = _config_init_command_lines(compose_text) | _supervisor_command_lines(compose_text)
    import_lines = _service_lines(compose_text, "db-import")
    gateway_lines = _service_lines(compose_text, "gateway")
    for lineno, line in enumerate(compose_text.splitlines()):
        if "$" not in line:
            continue
        if lineno in script_lines:
            if "$" in line.replace("$$", ""):
                errors.append(f"compose line {lineno + 1}: config-init script may only use `$$`")
            continue
        m = ENV_REF_LINE_RE.match(line)
        if m and m.group("key") == m.group("name"):
            continue
        m = OPTIONAL_REF_LINE_RE.match(line)
        if (m and m.group("key") == m.group("name") and m.group("name") in DB_IMPORT_OPTIONAL_ENV
                and lineno in import_lines):
            continue
        if (m and m.group("key") == m.group("name") and m.group("name") in GATEWAY_OPTIONAL_ENV
                and lineno in gateway_lines):
            continue
        errors.append(
            f"compose line {lineno + 1}: `$` is only allowed as `KEY: ${{KEY:?...}}` env values "
            f"(`${{KEY:-}}` only for {sorted(DB_IMPORT_OPTIONAL_ENV)} in db-import and "
            f"{sorted(GATEWAY_OPTIONAL_ENV)} in gateway)"
        )
    return errors


# --- canonical texts --------------------------------------------------------------
# The deployment files must equal these (pin fields and the derived seccomp
# profile / hash excepted). Edit them together with deploy/tee/.

CANONICAL_COMPOSE = r'''# Malibu gateway + tee-router - TEE staging CVM (Intel TDX, dstack OS >= 0.5.9).
#
# This file is the docker_compose_file that dstack measures into compose_hash,
# together with deploy/tee/pre-launch.sh (pre_launch_script) and the port
# policy from deploy/tee/phala.toml. Measured: services, images, hardening, the
# gateway config and Caddyfile templates below, and the NAMES of the env var
# references. NOT measured: the values of those variables (secrets, the
# coordinator / router / upstream endpoints and the model IDs); they arrive as
# encrypted env vars. See deploy/tee/README.md ("What is and is not measured").
# scripts/check_tee_compose.py holds the canonical text of this file (only
# the <pin> fields and TEE_ROUTER_CONFINEMENT_HASH may differ): change both in
# the same diff (`check_tee_compose.py --print-expected canonical-compose`).
#
# Request path:
#   Phala gateway (TLS, PROXY v2) -> caddy :8080 (proxy_protocol, sets XFF)
#     -> gateway 172.30.250.3:9443 (trusts only caddy 172.30.250.2/32)
#     -> tee-router 127.0.0.1:18443 (gateway and tee-router share the `netns`
#        network namespace: ehbp_upstream_url must be https or loopback)
#     -> TEE_ROUTER_UPSTREAM_URL (https)

name: malibu-tee-staging

# "unpinned": every pin field below must be the literal <pin>. "pinned": every
# pin field must hold the values printed by deploy/tee/build-images.sh. When
# this file changes, CI rebuilds from the pinned image-source-commit and fails
# unless digests and proof match; later main commits do not affect the pins
# (README "Pinning").
x-malibu-pin-state: <PIN>

# Measured templates. They contain no dollar sign, so compose interpolation never
# touches them; @@NAME@@ placeholders are filled by config-init from validated,
# single-line env values.
x-malibu-templates:
  gateway_yaml: &gateway_yaml_template |
    listen:
      bind_address: 172.30.250.3
      port: 9443

    proxy:
      # Only caddy may set X-Forwarded-For.
      trusted_cidrs:
        - 172.30.250.2/32

    public:
      base_url: "@@GATEWAY_PUBLIC_BASE_URL@@"

    coordinator:
      # Remote coordinator (buyer and operator APIs behind one HTTPS host,
      # path-routed): https://<coordinator-link-host>/...
      buyer_url: "@@COORDINATOR_BUYER_URL@@"
      operator_url: "@@COORDINATOR_OPERATOR_URL@@"
      operator_key: env:COORDINATOR_OPERATOR_KEY
      service_token: env:COORDINATOR_SERVICE_TOKEN
      # Separate credential for the coordinator seller-ledger and account
      # payout routes; empty sends service_token there.
      payout_token: env:COORDINATOR_PAYOUT_TOKEN
      # mTLS client certificate for every coordinator request (base64 of
      # the PEM, so it fits in one env value).
      client_cert_pem: env:COORDINATOR_CLIENT_CERT_PEM
      client_key_pem: env:COORDINATOR_CLIENT_KEY_PEM
      require_settlement_trailers: false

    storage:
      driver: sqlite
      db_path: /var/lib/malibu-gateway/gateway.db

    auth:
      key_prefix: mp_
      key_hash: hmac_sha256
      key_hash_secret: env:MACPROVIDER_KEY_HASH_SECRET
      github_oauth_enabled: false
      demo:
        signing_secret: env:MACPROVIDER_DEMO_SIGNING_SECRET
      wallet_sessions:
        enabled: false

    # Staging mints no public keys: instant signup off (config and kill
    # switch) and demo sessions paused.
    kill_switch:
      demo_only: true
      all_public_api: false
      instant_signup_off: true

    features:
      instant_signup:
        enabled: false
      ehbp:
        enabled: true
        max_request_bytes: 2097152

    router_backend:
      enabled: true
      base_url: "@@ROUTER_BACKEND_BASE_URL@@"
      api_key: env:MALIBU_ROUTER_API_KEY
      timeout_s: 120
      # Routed slots (SPEC-006-R030 item 5): 32 in flight, 16 per model.
      # A request that finds no free slot waits up to 5 s in a FIFO queue of
      # at most 32 before the usual 429 routed_backend_busy.
      max_concurrency: 32
      per_model_concurrency: 16
      slot_queue_max_wait_ms: 5000
      slot_queue_max_depth: 32
      breaker_failure_threshold: 5
      breaker_cooldown_s: 30
      models:
        - id: "@@TEE_STAGING_MODEL_ID@@"
          upstream_id: "@@TEE_STAGING_UPSTREAM_MODEL_ID@@"
          owned_by: malibu-tee-staging
          max_output_tokens: 8192
          context_window: 32768
          reasoning: false
          tools: false
          response_format: false
          ehbp_enabled: true
          ehbp_upstream_url: http://127.0.0.1:18443
          ehbp_inbound_token: env:TEE_ROUTER_INBOUND_TOKEN

  # The proxy_protocol `allow` range is added after the first deploy
  # (README "Port policy and deploy").
  caddyfile: &caddyfile_template |
    {
        admin off
        persist_config off
        auto_https off
        grace_period 60s
        servers :8080 {
            listener_wrappers {
                proxy_protocol {
                    timeout 5s
                    fallback_policy require
                }
            }
        }
    }

    http://:8080 {
        log {
            output discard
        }
        reverse_proxy 172.30.250.3:9443 {
            header_up X-Forwarded-For {remote_host}
            header_up X-Real-IP {remote_host}
            header_up X-Forwarded-Proto https
        }
    }

services:
  # One-shot renderer: validates the endpoint/model env values (single line,
  # strict pattern; fails closed otherwise), fills the measured templates and
  # writes them read-only into the staging-config volume.
  config-init:
    image: caddy:2.11.9-alpine@sha256:fc9cbc100585871d18d4e451cca7021785c90a7006087427ae5ceb3e4efe6424
    entrypoint: ["/bin/sh", "-c"]
    command:
      - |
        set -eu
        umask 022
        nl='
        '
        cr="$$(printf '\r')"
        url_re='^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$$'
        model_re='^[A-Za-z0-9._/:-]{1,128}$$'
        fail() { echo "config-init: $$1" >&2; exit 1; }
        check() {
          case "$$2" in *"$$nl"* | *"$$cr"*) fail "$$1 must be a single line" ;; esac
          printf '%s\n' "$$2" | grep -Eq "$$3" || fail "$$1 does not match $$3"
        }
        check GATEWAY_PUBLIC_BASE_URL "$${GATEWAY_PUBLIC_BASE_URL:-}" "$$url_re"
        check COORDINATOR_BUYER_URL "$${COORDINATOR_BUYER_URL:-}" "$$url_re"
        check COORDINATOR_OPERATOR_URL "$${COORDINATOR_OPERATOR_URL:-}" "$$url_re"
        check ROUTER_BACKEND_BASE_URL "$${ROUTER_BACKEND_BASE_URL:-}" "$$url_re"
        check TEE_STAGING_MODEL_ID "$${TEE_STAGING_MODEL_ID:-}" "$$model_re"
        check TEE_STAGING_UPSTREAM_MODEL_ID "$${TEE_STAGING_UPSTREAM_MODEL_ID:-}" "$$model_re"
        out="$${CONFIG_OUT_DIR:-/out}"
        printf '%s\n' "$$GATEWAY_YAML_TEMPLATE" | sed \
          -e "s|@@GATEWAY_PUBLIC_BASE_URL@@|$$GATEWAY_PUBLIC_BASE_URL|g" \
          -e "s|@@COORDINATOR_BUYER_URL@@|$$COORDINATOR_BUYER_URL|g" \
          -e "s|@@COORDINATOR_OPERATOR_URL@@|$$COORDINATOR_OPERATOR_URL|g" \
          -e "s|@@ROUTER_BACKEND_BASE_URL@@|$$ROUTER_BACKEND_BASE_URL|g" \
          -e "s|@@TEE_STAGING_MODEL_ID@@|$$TEE_STAGING_MODEL_ID|g" \
          -e "s|@@TEE_STAGING_UPSTREAM_MODEL_ID@@|$$TEE_STAGING_UPSTREAM_MODEL_ID|g" \
          > "$$out/.gateway.yaml.tmp"
        if grep -q '@@' "$$out/.gateway.yaml.tmp"; then fail "unrendered placeholder in gateway.yaml"; fi
        printf '%s\n' "$$CADDYFILE_TEMPLATE" > "$$out/.Caddyfile.tmp"
        chmod 0444 "$$out/.gateway.yaml.tmp" "$$out/.Caddyfile.tmp"
        mv -f "$$out/.gateway.yaml.tmp" "$$out/gateway.yaml"
        mv -f "$$out/.Caddyfile.tmp" "$$out/Caddyfile"
        echo "config-init: rendered gateway.yaml and Caddyfile"
    environment:
      GATEWAY_YAML_TEMPLATE: *gateway_yaml_template
      CADDYFILE_TEMPLATE: *caddyfile_template
      GATEWAY_PUBLIC_BASE_URL: ${GATEWAY_PUBLIC_BASE_URL:?required}
      COORDINATOR_BUYER_URL: ${COORDINATOR_BUYER_URL:?required}
      COORDINATOR_OPERATOR_URL: ${COORDINATOR_OPERATOR_URL:?required}
      ROUTER_BACKEND_BASE_URL: ${ROUTER_BACKEND_BASE_URL:?required}
      TEE_STAGING_MODEL_ID: ${TEE_STAGING_MODEL_ID:?required}
      TEE_STAGING_UPSTREAM_MODEL_ID: ${TEE_STAGING_UPSTREAM_MODEL_ID:?required}
    volumes:
      - staging-config:/out
    network_mode: none
    read_only: true
    cap_drop:
      - ALL
    ipc: private
    pids_limit: 32
    ulimits:
      core:
        soft: 0
        hard: 0
    security_opt:
      - no-new-privileges:true
    restart: "no"
    logging:
      driver: none

  # Holds the network namespace shared by gateway and tee-router, so either
  # can restart without stranding the other on a dead namespace.
  netns:
    image: registry.k8s.io/pause:3.10.1@sha256:e5b941ef8f71de54dc3a13398226c269ba217d06650a21bd3afcf9d890cf1f41
    networks:
      edge:
        ipv4_address: 172.30.250.3
    read_only: true
    cap_drop:
      - ALL
    ipc: private
    pids_limit: 8
    ulimits:
      core:
        soft: 0
        hard: 0
    security_opt:
      - no-new-privileges:true
    restart: unless-stopped
    logging:
      driver: none

  caddy:
    image: caddy:2.11.9-alpine@sha256:fc9cbc100585871d18d4e451cca7021785c90a7006087427ae5ceb3e4efe6424
    # Caddy binds its ports only once the gateway answers /readyz (it
    # accepts new work and its database answers), so a booting CVM never wins a
    # connection: the Phala gateway races connects across app replicas.
    # depends_on gateway also makes compose stop caddy first: its listener
    # closes at once and grace_period 60s lets in-flight requests finish
    # through a still-running gateway, inside the 75s grace.
    command: ["/bin/sh", "-c", "trap 'exit 0' TERM; until wget -q -T 2 -O /dev/null http://172.30.250.3:9443/readyz; do sleep 1; done; exec caddy run --adapter caddyfile --config /etc/malibu/Caddyfile"]
    user: "65532:65532"
    stop_grace_period: 75s
    environment:
      GOMEMLIMIT: "256MiB"
      XDG_CONFIG_HOME: /tmp/caddy-config
      XDG_DATA_HOME: /tmp/caddy-data
    depends_on:
      config-init:
        condition: service_completed_successfully
        restart: true
      gateway:
        condition: service_started
    ports:
      - "8080:8080"
    volumes:
      - staging-config:/etc/malibu:ro
    networks:
      edge:
        ipv4_address: 172.30.250.2
    read_only: true
    cap_drop:
      - ALL
    # Runs as non-root on :8080 and needs no privilege. The official caddy
    # binary carries file capability cap_net_bind_service, and exec fails with
    # EPERM unless that capability is in the bounding set; no-new-privileges
    # keeps a non-root process from actually gaining it.
    cap_add:
      - NET_BIND_SERVICE
    ipc: private
    pids_limit: 256
    ulimits:
      core:
        soft: 0
        hard: 0
      nofile:
        soft: 65536
        hard: 65536
    security_opt:
      - no-new-privileges:true
    tmpfs:
      - /tmp:rw,noexec,nosuid,nodev,size=16m
    restart: unless-stopped
    logging:
      driver: none

  gateway:
    # image-source-commit: <PIN>
    # image-inputs-id: <PIN>
    image: &gateway_image ghcr.io/malibuai/malibu-core-gateway@sha256:<PIN>
    command: ["-config", "/etc/malibu/gateway.yaml"]
    depends_on:
      config-init:
        condition: service_completed_successfully
        restart: true
      # A failed import keeps the gateway down. Later boots of an imported
      # database need nothing from db-import; the gateway keeps it locked
      # if its kill switch cannot be read (DB-IMPORT.md).
      db-import:
        condition: service_completed_successfully
      netns:
        condition: service_started
      tee-router:
        condition: service_started
    network_mode: service:netns
    stop_grace_period: 75s
    environment:
      GOMEMLIMIT: "1024MiB"
      MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS: "45"
      COORDINATOR_OPERATOR_KEY: ${COORDINATOR_OPERATOR_KEY:?required}
      COORDINATOR_SERVICE_TOKEN: ${COORDINATOR_SERVICE_TOKEN:?required}
      COORDINATOR_PAYOUT_TOKEN: ${COORDINATOR_PAYOUT_TOKEN:-}
      COORDINATOR_CLIENT_CERT_PEM: ${COORDINATOR_CLIENT_CERT_PEM:?required}
      COORDINATOR_CLIENT_KEY_PEM: ${COORDINATOR_CLIENT_KEY_PEM:?required}
      MACPROVIDER_KEY_HASH_SECRET: ${MACPROVIDER_KEY_HASH_SECRET:?required}
      MACPROVIDER_DEMO_SIGNING_SECRET: ${MACPROVIDER_DEMO_SIGNING_SECRET:?required}
      MALIBU_ROUTER_API_KEY: ${MALIBU_ROUTER_API_KEY:?required}
      TEE_ROUTER_INBOUND_TOKEN: ${TEE_ROUTER_INBOUND_TOKEN:?required}
    volumes:
      - staging-config:/etc/malibu:ro
      - gateway-data:/var/lib/malibu-gateway
    read_only: true
    cap_drop:
      - ALL
    ipc: private
    pids_limit: 512
    ulimits:
      core:
        soft: 0
        hard: 0
      nofile:
        soft: 65536
        hard: 65536
    # Docker's default seccomp profile. gateway-tee.seccomp.json is the
    # tee-router profile; it omits syscalls that SQLite and the settlement
    # journal use (README "Hardening").
    security_opt:
      - no-new-privileges:true
    tmpfs:
      - /tmp:rw,noexec,nosuid,nodev,size=32m
    restart: unless-stopped
    logging:
      driver: none

  # One-shot `gateway -import-db`, before the gateway on every boot
  # (deploy/tee/DB-IMPORT.md). With the three DB_IMPORT_* values set it
  # imports an encrypted gateway.db into the empty gateway-data volume and
  # locks it down; otherwise it only clears its own leftovers. A normal
  # deploy leaves the three values empty. Not measured: dstack 0.6 lets no
  # app extend RTMR3, so the attestation does not identify the imported
  # database. It reads only storage.driver and storage.db_path from the
  # gateway config, so it gets none of the gateway secrets and no dstack
  # socket. Same image as the gateway (YAML alias, one pin).
  db-import:
    image: *gateway_image
    command: ["-config", "/etc/malibu/gateway.yaml", "-import-db"]
    depends_on:
      config-init:
        condition: service_completed_successfully
    # Outbound https for the download; its own edge address, no ports.
    networks:
      edge:
        ipv4_address: 172.30.250.4
    environment:
      # Optional: all three or none (empty = no import).
      DB_IMPORT_URL: ${DB_IMPORT_URL:-}
      DB_IMPORT_KEY: ${DB_IMPORT_KEY:-}
      DB_IMPORT_SHA256: ${DB_IMPORT_SHA256:-}
    volumes:
      - staging-config:/etc/malibu:ro
      - gateway-data:/var/lib/malibu-gateway
    read_only: true
    cap_drop:
      - ALL
    ipc: private
    pids_limit: 128
    ulimits:
      core:
        soft: 0
        hard: 0
    # Docker's default seccomp profile, as the gateway (SQLite).
    security_opt:
      - no-new-privileges:true
    tmpfs:
      - /tmp:rw,noexec,nosuid,nodev,size=32m
    restart: "no"
    logging:
      driver: none

  tee-router:
    # image-source-commit: <PIN>
    # image-inputs-id: <PIN>
    image: ghcr.io/malibuai/malibu-core-tee-router@sha256:<PIN>
    depends_on:
      netns:
        condition: service_started
    # Same namespace as the gateway: listens on loopback only.
    network_mode: service:netns
    stop_grace_period: 75s
    environment:
      GOMEMLIMIT: "900MiB"
      TEE_ROUTER_LISTEN: 127.0.0.1:18443
      TEE_ROUTER_UPSTREAM_URL: ${TEE_ROUTER_UPSTREAM_URL:?required}
      TEE_ROUTER_UPSTREAM_API_KEY: ${TEE_ROUTER_UPSTREAM_API_KEY:?required}
      TEE_ROUTER_INBOUND_TOKEN: ${TEE_ROUTER_INBOUND_TOKEN:?required}
      TEE_ROUTER_BOUNDARY: tee
      TEE_ROUTER_REQUIRE_EHBP: "true"
      TEE_ROUTER_STRICT_ZDR: "true"
      TEE_ROUTER_TDX_QUOTE_SOCKET: /var/run/dstack.sock
      # sha256 of security/confinement/gateway-tee.seccomp.json, the profile
      # installed by pre-launch.sh and applied below (security_opt).
      TEE_ROUTER_CONFINEMENT_HASH: <PROFILE_SHA256>
      # sha256 of the tee-router binary ZDR proof printed by tee-images.yml.
      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: <PIN>
    volumes:
      # The only mount: the dstack guest-agent socket, read-only. RAM-only
      # otherwise (no key file, no data volume).
      - type: bind
        source: /var/run/dstack.sock
        target: /var/run/dstack.sock
        read_only: true
    read_only: true
    cap_drop:
      - ALL
    ipc: private
    pids_limit: 256
    ulimits:
      core:
        soft: 0
        hard: 0
      nofile:
        soft: 65536
        hard: 65536
    security_opt:
      - no-new-privileges:true
      - seccomp:/dstack/malibu-confinement/gateway-tee.seccomp.json
    tmpfs:
      - /tmp:rw,noexec,nosuid,nodev,size=16m
    restart: unless-stopped
    logging:
      driver: none

networks:
  edge:
    driver: bridge
    ipam:
      config:
        - subnet: 172.30.250.0/29

volumes:
  # KMS-encrypted CVM disk: gateway.db and <db dir>/settlement-journal.
  gateway-data:
  # Rendered configs, rewritten by config-init on every up. No secrets.
  staging-config:
'''

CANONICAL_PRELAUNCH = r'''# shellcheck shell=bash
# Malibu TEE staging pre-launch script (deploy/tee/README.md).
#
# Deployed with `phala deploy --pre-launch-script pre-launch.sh`; the text is
# stored as app-compose.json `pre_launch_script`, so it is part of the measured
# compose_hash. dstack sources it with bash in /dstack before
# `docker compose up`; `exit 1` here stops the launch.
#
# It installs security/confinement/gateway-tee.seccomp.json, embedded below
# byte for byte, at the fixed path that docker-compose.staging.yaml references
# with `security_opt: seccomp:...`, and fails closed at every step unless the
# installed file hashes to the repo profile's sha256 (also
# TEE_ROUTER_CONFINEMENT_HASH). scripts/check_tee_compose.py requires this
# file to equal its canonical text with the profile and hash derived from the
# repo profile.
#
# This replaces the Phala Cloud default pre-launch script (registry login and
# cleanup helpers); the images are public on GHCR, so no login is needed.
malibu_fail() {
  echo "malibu pre-launch: FAILED: $*; refusing to start containers" >&2
  exit 1
}
malibu_dir=/dstack/malibu-confinement
malibu_profile="$malibu_dir/gateway-tee.seccomp.json"
malibu_want=<PROFILE_SHA256>
mkdir -p "$malibu_dir" || malibu_fail "mkdir $malibu_dir"
malibu_tmp="$(mktemp "$malibu_dir/.gateway-tee.seccomp.json.XXXXXX")" || malibu_fail "mktemp in $malibu_dir"
cat >"$malibu_tmp" <<'MALIBU_SECCOMP_PROFILE_EOF' || malibu_fail "write $malibu_tmp"
<PROFILE_JSON>MALIBU_SECCOMP_PROFILE_EOF
malibu_sum="$(sha256sum "$malibu_tmp")" || malibu_fail "sha256sum $malibu_tmp"
if [ "${malibu_sum%% *}" != "$malibu_want" ]; then
  rm -f "$malibu_tmp"
  malibu_fail "written profile sha256 ${malibu_sum%% *} != $malibu_want"
fi
chmod 0444 "$malibu_tmp" || malibu_fail "chmod $malibu_tmp"
mv -f "$malibu_tmp" "$malibu_profile" || malibu_fail "mv to $malibu_profile"
malibu_sum="$(sha256sum "$malibu_profile")" || malibu_fail "sha256sum $malibu_profile"
if [ "${malibu_sum%% *}" != "$malibu_want" ]; then
  malibu_fail "installed profile sha256 ${malibu_sum%% *} != $malibu_want"
fi
echo "malibu pre-launch: installed $malibu_profile ($malibu_want)"
unset -f malibu_fail
unset malibu_dir malibu_profile malibu_want malibu_tmp malibu_sum
'''

CANONICAL_PHALA: dict[str, Any] = {'compose_file': 'docker-compose.staging.yaml',
 'env_file': '.env.staging',
 'public_logs': False,
 'public_sysinfo': False,
 'public_tcbinfo': True,
 'secure_time': True,
 'port_policy': {'restrict_mode': True, 'ports': [{'port': 8080, 'pp': True}, {'port': 8090}]}}


CANONICAL_PROD_PHALA: dict[str, Any] = {
    "compose_file": "docker-compose.prod.yaml",
    "env_file": ".env.prod",
    "public_logs": False,
    "public_sysinfo": False,
    "public_tcbinfo": True,
    "secure_time": True,
    "port_policy": {"restrict_mode": True, "ports": [{"port": 443, "pp": True}, {"port": 8080, "pp": True}, {"port": 8090}, {"port": PEER_PORT}]},
}

CANONICAL_STANDBY_PHALA: dict[str, Any] = {
    "compose_file": "docker-compose.standby.yaml",
    "env_file": ".env.standby",
    "public_logs": False,
    "public_sysinfo": False,
    "public_tcbinfo": True,
    "secure_time": True,
    "port_policy": {"restrict_mode": True, "ports": [{"port": 443, "pp": True}, {"port": 8080, "pp": True}, {"port": 8090}, {"port": PEER_PORT}]},
}

# Pinned canonical hash of deploy/tee/docker-compose.standby.yaml.
# Update with: python3 scripts/check_tee_compose.py --print-expected standby-hash
STANDBY_CANONICAL_SHA256 = "dd4a7a45109622f742477b6f9909f5753420151a3cc2ecbb0a4599b191a997e4"


def prod_is_attested(services: Any) -> bool:
    """Whether the prod tee-router carries any attested-upstream marker."""
    tr = services.get("tee-router") if isinstance(services, dict) else None
    if not isinstance(tr, dict):
        return False
    return bool(ATTESTED_MARKER_ENV & set(_env(tr))) or str(tr.get("image", "")).startswith(ATTESTED_IMAGE_REPO)


def _mem_limit_bytes(value: Any) -> int | None:
    m = MEM_LIMIT_RE.fullmatch(value) if isinstance(value, str) else None
    return int(m.group(1)) * {"k": 1 << 10, "m": 1 << 20, "g": 1 << 30}[m.group(2)] if m else None


def _gomemlimit_bytes(value: Any) -> int | None:
    m = GOMEMLIMIT_RE.fullmatch(value) if isinstance(value, str) else None
    return int(m.group(1)) * {"MiB": 1 << 20, "GiB": 1 << 30}[m.group(2)] if m else None


def check_prod_attested(services: dict[str, Any], prod_compose_text: str, sealed_only: Any,
                        staging_proof: str = "", staging_source: str = "") -> list[str]:
    """Attested-upstream mode of the prod tee-router (SPEC-054-R010)."""
    p = "docker-compose.prod.yaml: tee-router (attested upstream)"
    errors: list[str] = []
    tr = services["tee-router"]
    env = _env(tr)
    if set(env) != TEE_ROUTER_ATTESTED_ENV:
        errors.append(f"{p}: environment must be exactly {sorted(TEE_ROUTER_ATTESTED_ENV)} "
                      "(no TEE_ROUTER_UPSTREAM_URL)")
    for key, want in TEE_ROUTER_ATTESTED_LITERAL_ENV.items():
        if env.get(key) != want:
            errors.append(f"{p}: {key} must be {want!r}")
    for key in sorted(TEE_ROUTER_ATTESTED_REF_ENV):
        m = REQUIRED_REF_RE.match(env.get(key, ""))
        if not m or m.group("name") != key:
            errors.append(f"{p}: {key} must be a required ${{{key}:?...}} reference")
    policy_sha = env.get("TEE_ROUTER_UPSTREAM_POLICY_SHA256")
    policy_lines = ATTESTED_POLICY_LINE_RE.findall(prod_compose_text)
    if (not isinstance(policy_sha, str) or not re.fullmatch(r"[0-9a-f]{64}", policy_sha) or policy_sha == "0" * 64
            or policy_lines != [policy_sha]):
        errors.append(f"{p}: TEE_ROUTER_UPSTREAM_POLICY_SHA256 must be the policy's sha256, written as "
                      '"<64 lowercase hex>" (quoted) on its own line')
    image = str(tr.get("image", ""))
    if not re.fullmatch(re.escape(ATTESTED_IMAGE_REPO) + r"@sha256:[0-9a-f]{64}", image):
        errors.append(f"{p}: image must be {ATTESTED_IMAGE_REPO}@sha256:<64 hex>")
    blocks = ATTESTED_BLOCK_RE.findall(prod_compose_text)
    if len(blocks) != 1:
        errors.append(f"{p}: the service must start with `# attested-core-commit: <40 hex>`, "
                      "`# attested-overlay-commit: <40 hex>` and the image line, in that order")
    else:
        core, _overlay, block_image = blocks[0]
        if block_image != image:
            errors.append(f"{p}: the image under the attested commit lines must be the service's image")
        sources = re.findall(r"^    # image-source-commit: (\S+)$", prod_compose_text, re.M)
        if sources != [core] or (staging_source and core != staging_source):
            errors.append(f"{p}: attested-core-commit must equal the gateway image-source-commit "
                          "(both images from one reviewed commit, which has the sealed-only gateway)")
    for marker in ATTESTED_UNIQUE_STRINGS:
        if prod_compose_text.count(marker) != 1:
            errors.append(f"{p}: {marker!r} must appear exactly once in the file")
    proof = env.get("TEE_ROUTER_BINARY_ZDR_PROOF_SHA256", "")
    if staging_proof and proof == staging_proof:
        errors.append(f"{p}: TEE_ROUTER_BINARY_ZDR_PROOF_SHA256 must be the attested binary's proof "
                      "(from the private build), not the public tee-router's")
    limit = _mem_limit_bytes(tr.get("mem_limit"))
    gomem = _gomemlimit_bytes(env.get("GOMEMLIMIT"))
    if limit is None:
        errors.append(f"{p}: mem_limit must be set as <n>k, <n>m or <n>g")
    elif not 256 * 1024 * 1024 <= limit <= 4 * 1024 * 1024 * 1024:
        errors.append(f"{p}: mem_limit must be between 256m and 4g")
    if gomem is None:
        errors.append(f"{p}: GOMEMLIMIT must be set as <n>MiB or <n>GiB")
    if limit is not None and gomem is not None and gomem * 100 > limit * ATTESTED_GOMEMLIMIT_MAX_PERCENT:
        errors.append(f"{p}: GOMEMLIMIT must be at most {ATTESTED_GOMEMLIMIT_MAX_PERCENT}% of mem_limit")
    if sealed_only is not True:
        errors.append("docker-compose.prod.yaml: features.ehbp.tee_sealed_only must be true with the "
                      "attested-upstream tee-router (a -tee model is then served only sealed)")
    return errors


def prod_config_init_sha256(services: Any) -> str:
    """sha256 of the prod config-init command (list items joined with NUL)."""
    try:
        cmd = services["config-init"]["command"]
    except (KeyError, TypeError):
        return ""
    if not isinstance(cmd, list):
        return ""
    return hashlib.sha256("\x00".join(str(x) for x in cmd).encode()).hexdigest()


def prod_canonical_doc(doc: dict[str, Any], attested: bool) -> dict[str, Any]:
    """The prod document with the repin and cutover fields masked.

    Masked: the gateway and db-import image digests (equal to staging's,
    checked by parity); tee-router's image, environment and mem_limit (exact
    checks per mode in check_prod / check_prod_attested); config-init's copies
    of the templates (checked equal to the anchors); the pin state; and in
    attested mode the exact `ehbp: tee_sealed_only: true` lines of the gateway
    template."""
    d = copy.deepcopy(doc)
    d.pop("x-malibu-pin-state", None)
    services = d.get("services") if isinstance(d.get("services"), dict) else {}
    for name in ("gateway", "db-import", "peer-key-init"):
        if isinstance(services.get(name), dict) and "image" in services[name]:
            services[name]["image"] = PIN_TOKEN
    if isinstance(services.get("tee-router"), dict):
        for key in ("image", "environment", "mem_limit"):
            services["tee-router"].pop(key, None)
    ci_env = (services.get("config-init") or {}).get("environment") if isinstance(services.get("config-init"), dict) else None
    if isinstance(ci_env, dict):
        for key in ("GATEWAY_YAML_TEMPLATE", "CADDYFILE_TEMPLATE", "OPS_CADDYFILE_TEMPLATE"):
            if key in ci_env:
                ci_env[key] = "<template>"
    templates = d.get("x-malibu-templates")
    if attested and isinstance(templates, dict) and isinstance(templates.get("gateway_yaml"), str):
        gw = templates["gateway_yaml"]
        top = re.compile(r"^" + re.escape(PROD_SEALED_ONLY_LINES), re.M)
        if len(re.findall(r"^features:", gw, re.M)) == 1 and len(top.findall(gw)) == 1:
            templates["gateway_yaml"] = top.sub("features:\n", gw)
    return d


def prod_canonical_sha256(doc: dict[str, Any], attested: bool) -> str:
    def plain(node: Any) -> Any:
        if isinstance(node, dict):
            if not all(isinstance(k, str) for k in node):
                raise ValueError("non-string mapping key")
            return {k: plain(v) for k, v in node.items()}
        if isinstance(node, list):
            return [plain(v) for v in node]
        if node is None or isinstance(node, (str, bool, int, float)):
            return node
        raise ValueError(f"unsupported YAML value type {type(node).__name__}")

    try:
        blob = json.dumps(plain(prod_canonical_doc(doc, attested)), sort_keys=True, separators=(",", ":"))
    except (ValueError, TypeError, RecursionError) as exc:
        return f"unhashable: {exc}"
    return hashlib.sha256(blob.encode()).hexdigest()


class _NoDupSafeLoader(yaml.SafeLoader):
    pass


def _construct_no_dup(loader: yaml.SafeLoader, node: yaml.MappingNode, deep: bool = False) -> dict[Any, Any]:
    seen: set[Any] = set()
    for key_node, _ in node.value:
        key = loader.construct_object(key_node, deep=deep)
        if key in seen:
            raise yaml.constructor.ConstructorError(
                "while constructing a mapping", node.start_mark, f"duplicate key {key!r}", key_node.start_mark
            )
        seen.add(key)
    return yaml.SafeLoader.construct_mapping(loader, node, deep=deep)


_NoDupSafeLoader.add_constructor(yaml.resolver.BaseResolver.DEFAULT_MAPPING_TAG, _construct_no_dup)


def _parsed_strings(node: Any) -> list[str]:
    """Every string (key or value) in a parsed YAML document."""
    if isinstance(node, str):
        return [node]
    if isinstance(node, dict):
        return [x for k, v in node.items() for x in _parsed_strings(k) + _parsed_strings(v)]
    if isinstance(node, list):
        return [x for v in node for x in _parsed_strings(v)]
    return []


def check_compose_escapes(name: str, compose_text: str) -> list[str]:
    """No double-quoted scalar may use a backslash escape. Escapes (\\x24 for `$`,
    an escaped line break) would let a value differ from the text the line
    checks read; the committed files use none."""
    errors: list[str] = []
    try:
        for ev in yaml.parse(compose_text):
            if isinstance(ev, yaml.ScalarEvent) and ev.style == '"' and \
                    "\\" in compose_text[ev.start_mark.index:ev.end_mark.index]:
                errors.append(f"{name}: line {ev.start_mark.line + 1}: no backslash escapes in double-quoted values")
            if isinstance(ev, yaml.ScalarEvent) and ev.style in ("'", '"') and ev.start_mark.line != ev.end_mark.line:
                errors.append(f"{name}: line {ev.start_mark.line + 1}: quoted values must fit on one line")
    except yaml.YAMLError:
        pass
    try:
        yaml.load(compose_text, Loader=_NoDupSafeLoader)
    except yaml.YAMLError as exc:
        errors.append(f"{name}: invalid YAML or duplicate key: {str(exc).splitlines()[0]}")
    return errors


# --- prod Caddyfile routes -------------------------------------------------------

# Which paths each prod site forwards to the gateway. The canonical hash pins
# the whole file; these literal rules keep the route set reviewable on its own
# and refuse a wider matcher even when the hash is updated with it.
PROD_GATEWAY_UPSTREAM = f"{NETNS_IP}:{GATEWAY_PORT}"
PROD_PUBLIC_GATEWAY_PATHS = ["/v1/*", "/auth/*", "/account", "/docs", "/privacy", "/healthz", "/.well-known/*"]
# The only /admin paths on the public TLS site (SPEC-006-R042).
PROD_PUBLIC_ADMIN_MATCHERS: dict[str, list[list[str]]] = {
    "@admin_tickets": [["path", "/admin/tickets", "/admin/tickets/*"]],
    "@admin_read": [
        ["method", "GET"],
        ["path", "/admin/replication/status", "/admin/signup-metrics", "/admin/signups/summary",
         "/admin/seller/analytics"],
    ],
    "@admin_support_grants": [
        ["method", "POST"],
        ["path", "/admin/support/grants/credit", "/admin/support/grants/unlimited", "/admin/support/grants/lookup"],
    ],
}
PROD_INSTANCE_MATCHER = [["path", "/healthz", "/admin/*"]]
# The regional API site. A regional L4 SNI passthrough sends it to the same
# :443, so TLS still ends in this CVM, but every buyer behind it reaches the
# gateway with the proxy's one client IP. It forwards only this allowlist:
# inference, EHBP/attestation and API-key reads. A gateway route added later
# stays 404 here until it is listed, after checking that it keys no limit on
# the client IP.
PROD_REGIONAL_SITE = f"sg.api.malibu.tech:{PROD_HTTPS_INTERNAL_PORT}"
PROD_REGIONAL_GATEWAY_PATHS = [
    "/v1/chat/completions", "/v1/messages", "/v1/messages/count_tokens", "/v1/responses", "/v1/audio/speech",
    "/v1/audio/transcriptions", "/v1/images/generations", "/v1/images/edits", "/v1/videos", "/v1/videos/*",
    "/v1/realtime", "/v1/swarm/completions", "/v1/swarm/batch/completions", "/v1/models", "/v1/balance",
    "/v1/usage", "/v1/activity", "/v1/receipts/*", "/v1/media/charges", "/v1/ehbp/keys", "/v1/ehbp/attestation",
    "/v1/ehbp/upstream-evidence/*", "/v1/.well-known/hpke-keys", "/.well-known/hpke-keys", "/healthz", "/privacy",
]
# Paths the regional site must answer 404 (checked by routing each one
# through the committed matchers, first match wins, as Caddy orders
# `handle` blocks with named matchers).
PROD_REGIONAL_MUST_404 = (
    "/auth/github/start", "/auth/demo-session", "/auth/api-keys", "/account", "/docs", "/admin/tickets",
    "/admin/replication/status", "/admin/support/grants/credit", "/admin/support/grants/lookup", "/admin/kill-switch",
    "/v1/auth/appattest/challenge", "/v1/auth/appattest/guest", "/v1/auth/appattest/link",
    "/V1/Auth/AppAttest/Challenge", "/v1/auth/email/start", "/v1/auth/wallet/challenge", "/v1/auth/device/start",
    "/v1/auth/apple/exchange", "/v1/signup/instant", "/v1/app/free-quota", "/v1/account/notifications",
    "/v1/balance/account", "/v1/balance/stripe/checkout", "/v1/promos/claim", "/v1/promos/validate",
    "/v1/plans/unlimited/checkout", "/v1/seller/auth/challenge", "/v1/seller/auth/keys",
    "/v1/seller/reports/stolen-key", "/v1/affiliate/click", "/v1/feedback", "/v1/support/chat", "/v1/tickets",
    "/v1/tickets/1", "/v1/webhooks/stripe", "/v1/notifications/unsubscribe", "/v1/pool/check", "/poolz",
    "/v1/stats/router.json", "/v1/verify/models.json", "/_relay/x", "/ws/provider", "/metrics", "/readyz", "/",
    "/v1/seller/discover", "/v1/seller/offers", "/v1/seller/payouts/withdraw", "/v1/flop/opt-out", "/v1/plans",
    "/v1/keys", "/v1/payout/x", "/v1/stake", "/v1/creator/x", "/v1/affiliate/x", "/v1/status", "/v1/rate-card",
    "/v1/chat/completions/", "/v1/balance/account", "/v1/balance/", "/internal/front-door",
)
PROD_REGIONAL_MUST_FORWARD = (
    "/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/models", "/v1/balance",
    "/v1/usage", "/v1/ehbp/attestation", "/v1/.well-known/hpke-keys", "/.well-known/hpke-keys",
    "/healthz", "/privacy", "/v1/videos/abc", "/v1/receipts/abc",
)
PROD_GATEWAY_HANDLE = [(["import", "gateway_upstream"], None)]
PROD_REGIONAL_GATEWAY_HANDLE = [(["import", "gateway_upstream_regional"], None)]
# The whole global options block of each prod Caddyfile, as parsed by
# _parse_caddy_blocks. Caddy keeps the last of a repeated option, so a
# required line alone is not enough: an added `fallback_policy ignore`
# would drop the PROXY protocol client address for every request.
_PROXY_PROTOCOL = (["proxy_protocol"], [(["timeout", "5s"], None), (["fallback_policy", "require"], None)])
PROD_CADDY_GLOBAL = [
    (["admin", "off"], None), (["persist_config", "off"], None), (["auto_https", "disable_redirects"], None),
    (["https_port", str(PROD_HTTPS_INTERNAL_PORT)], None), (["grace_period", PROD_CADDY_GRACE_PERIOD], None),
    (["servers", f":{PROD_HTTPS_INTERNAL_PORT}"], [
        (["protocols", "h1", "h2"], None), (["strict_sni_host", "on"], None),
        (["listener_wrappers"], [_PROXY_PROTOCOL, (["tls"], None)])]),
]
PROD_OPS_CADDY_GLOBAL = [
    (["admin", "off"], None), (["persist_config", "off"], None), (["auto_https", "off"], None),
    (["grace_period", "5s"], None),
    (["servers", f":{PUBLISHED_PORT}"], [(["listener_wrappers"], [_PROXY_PROTOCOL])]),
]
# The only header_up lines of (gateway_upstream) and (gateway_upstream_regional), in order.
PROD_GATEWAY_HEADER_UP = [
    ["header_up", "-X-MacProvider-Internal-Conv"],
    ["header_up", "-X-MacProvider-Internal-Conv-Cache"],
    ["header_up", "-X-MacProvider-Internal-Source"],
    ["header_up", "-X-MacProvider-Internal-Wholesale"],
    ["header_up", "-X-Malibu-Ingress"],
    ["header_up", "X-Forwarded-For", "{remote_host}"],
    ["header_up", "X-Real-IP", "{remote_host}"],
    ["header_up", "X-Forwarded-Proto", "https"],
]
PROD_REGIONAL_GATEWAY_HEADER_UP = [
    ["header_up", "-X-MacProvider-Internal-Conv"],
    ["header_up", "-X-MacProvider-Internal-Conv-Cache"],
    ["header_up", "-X-MacProvider-Internal-Source"],
    ["header_up", "-X-MacProvider-Internal-Wholesale"],
    ["header_up", "X-Malibu-Ingress", "regional"],
    ["header_up", "X-Forwarded-For", "{remote_host}"],
    ["header_up", "X-Real-IP", "{remote_host}"],
    ["header_up", "X-Forwarded-Proto", "https"],
]
PROD_ROUTE_DIRECTIVES = {"log", "header", "encode", "handle"}
PROD_HANDLE_DIRECTIVES = {"header", "respond", "reverse_proxy", "import"}
# Never forwarded by name on any site matcher: they are reached through the
# instance site's /admin/* only.
PROD_FORBIDDEN_ROUTE_STRINGS = (
    "/admin/replication/fence",
    "/admin/replication/unfence",
    "/admin/replication/demote-reset",
    "/admin/kill-switch",
)


def _go_space(ch: str) -> bool:
    """Go's unicode.IsSpace, which Caddy's lexer uses: Python's isspace also
    counts the ASCII separators 0x1C-0x1F, Go does not."""
    return ch.isspace() and ch not in "\x1c\x1d\x1e\x1f"


def _caddy_tokens(text: str) -> list[tuple[int, list[tuple[str, bool]]]]:
    """Tokens of a Caddyfile per line as [(line, [(text, quoted)])], read the
    way Caddy 2.11's lexer (caddyconfig/caddyfile/lexer.go) reads them: a
    quote or backquote opens a string only at the start of a token, `\\`
    escapes the next character outside backquotes, `#` starts a comment only
    at the start of a token.

    The route checks work on lines, so every construct that lets Caddy read
    across lines differently is refused (ValueError): a quoted token that
    spans lines, a `\\` line continuation, a heredoc, and a comment after
    other tokens on its line."""
    lines: dict[int, list[tuple[str, bool]]] = {}
    i, n, line = 0, len(text), 1
    while i < n:
        val: list[str] = []
        quoted = bt = escaped = comment = False
        start = line
        closed = False
        while i < n:
            ch = text[i]
            i += 1
            if not escaped and not bt and ch == "\\":
                escaped = True
                continue
            if quoted or bt:
                if quoted and escaped:
                    if ch != '"':
                        val.append("\\")
                    escaped = False
                elif (quoted and ch == '"') or (bt and ch == "`"):
                    closed = True
                    break
                if ch == "\n":
                    raise ValueError(f"line {start}: a quoted value must close on the same line")
                val.append(ch)
                continue
            if _go_space(ch):
                if ch == "\r":
                    continue
                if ch == "\n":
                    if escaped:
                        raise ValueError(f"line {line}: a line ending in a backslash continues it; not allowed")
                    line += 1
                    comment = False
                if val:
                    break
                continue
            if ch == "#" and not val:
                if lines.get(line) and not comment:
                    raise ValueError(f"line {line}: a comment must be on its own line")
                comment = True
            if comment:
                continue
            if not val:
                start = line
                if ch == '"':
                    quoted = True
                    continue
                if ch == "`":
                    bt = True
                    continue
            if escaped:
                if ch != "<":
                    val.append("\\")
                escaped = False
            val.append(ch)
        if quoted or bt:
            if not closed:
                raise ValueError(f"line {start}: a quoted value must close on the same line")
            lines.setdefault(start, []).append(("".join(val), True))
            continue
        if val:
            tok = "".join(val)
            if tok.startswith("<<") or tok.startswith("\\<<"):
                raise ValueError(f"line {start}: heredocs are not allowed")
            lines.setdefault(start, []).append((tok, False))
    return sorted(lines.items())


def _parse_caddy_blocks(text: str) -> list[tuple[list[str], Any]]:
    """Block structure of a Caddyfile as [(tokens, children|None)], from
    _caddy_tokens. A block opens with an unquoted `{` that ends its line and
    closes with a line holding only an unquoted `}`; an unquoted `{` or `}`
    anywhere else is refused. Quoted tokens keep their text without quotes."""
    root: list[tuple[list[str], Any]] = []
    stack = [root]
    for line, toks in _caddy_tokens(text):
        if toks == [("}", False)]:
            if len(stack) == 1:
                raise ValueError("unbalanced '}' in Caddyfile")
            stack.pop()
            continue
        tokens = [t for t, _ in toks]
        if any(not q and t in ("{", "}") for t, q in toks[:-1]) or toks[-1] == ("}", False):
            raise ValueError(f"line {line}: unsupported Caddyfile line")
        if toks[-1] == ("{", False):
            if len(tokens) == 1 and len(stack) > 1:
                raise ValueError("a block needs a directive or matcher name before '{'")
            children: list[tuple[list[str], Any]] = []
            stack[-1].append((tokens[:-1], children))
            stack.append(children)
        else:
            stack[-1].append((tokens, None))
    if len(stack) != 1:
        raise ValueError("unbalanced '{' in Caddyfile")
    return root


def _admin_capable_path(token: str) -> bool:
    """Whether a `path` matcher token can match a path under /admin.

    Caddy compares paths case-insensitively; `*` at the end is a prefix match
    and `*` at the start a suffix or substring match."""
    t = token.lower()
    if "*" not in t:
        return t == "/admin" or t.startswith("/admin/")
    if t.startswith("*"):
        return True
    literal = t.split("*", 1)[0]
    return literal.startswith("/admin") or "/admin/".startswith(literal)


def _matcher_lines(tokens: list[str], children: Any) -> list[list[str]] | None:
    """The matcher directives of a named matcher definition, or None if malformed."""
    if children is None:
        return [tokens[1:]] if len(tokens) > 1 else None
    if len(tokens) != 1 or any(c is not None or not t for t, c in children):
        return None
    return [t for t, _ in children]


def _check_prod_route_block(label: str, body: list[tuple[list[str], Any]],
                            admin_matchers: dict[str, list[list[str]]],
                            upstream_import: str = "gateway_upstream") -> list[str]:
    """One prod site's routes: named matchers, one `handle` per matcher, and a
    final catch-all `handle` that answers 404. `admin_matchers` are the only
    matchers that may name or cover a path under /admin."""
    want_handle = [(["import", upstream_import], None)]
    errors: list[str] = []
    matchers: dict[str, list[list[str]]] = {}
    used: list[str] = []
    default_handles = 0
    for tokens, children in body:
        if not tokens:
            errors.append(f"{label}: a block needs a directive or matcher name before '{{'")
            continue
        head = tokens[0]
        if head.startswith("@"):
            lines = _matcher_lines(tokens, children)
            if lines is None:
                errors.append(f"{label}: matcher {head} is malformed")
                continue
            if head in matchers:
                errors.append(f"{label}: matcher {head} is defined more than once")
            matchers[head] = lines
            if not any(line[:1] == ["path"] for line in lines):
                errors.append(f"{label}: matcher {head} needs a `path` line")
            for line in lines:
                if line[0] not in ("path", "method") or len(line) < 2:
                    errors.append(f"{label}: matcher {head} may only use `path` and `method`, found {' '.join(line)!r}")
                    continue
                if line[0] != "path":
                    continue
                for arg in line[1:]:
                    if "{" in arg or "%" in arg:
                        errors.append(f"{label}: matcher {head} path {arg!r} may not use placeholders or escapes")
                    elif head not in admin_matchers and _admin_capable_path(arg):
                        errors.append(f"{label}: matcher {head} path {arg!r} can match a path under /admin; "
                                      f"only {sorted(admin_matchers)} may")
            continue
        if head not in PROD_ROUTE_DIRECTIVES:
            errors.append(f"{label}: directive {head!r} is not allowed here "
                          f"(only {sorted(PROD_ROUTE_DIRECTIVES)} and named matchers)")
            continue
        if head == "encode" and (len(tokens) != 3 or not tokens[1].startswith("@")):
            errors.append(f"{label}: `encode` must name one matcher")
        if head != "handle":
            continue
        if children is None:
            errors.append(f"{label}: `handle` needs a block")
            continue
        for inner, inner_children in children:
            if inner[0] not in PROD_HANDLE_DIRECTIVES:
                errors.append(f"{label}: `{inner[0]}` is not allowed inside a handle")
            if inner[0] == "import" and inner != ["import", upstream_import]:
                errors.append(f"{label}: a handle may only import {upstream_import}")
            if inner[0] == "reverse_proxy" and (len(inner) != 2 or inner[1] == PROD_GATEWAY_UPSTREAM
                                                or inner_children is None):
                errors.append(f"{label}: a handle reaches the gateway only through `import {upstream_import}`")
            elif inner[0] == "reverse_proxy" and inner[1] != "@@UPSTREAM_ORIGIN_URL@@":
                errors.append(f"{label}: a handle may proxy only to @@UPSTREAM_ORIGIN_URL@@ (the gateway only "
                              f"through `import {upstream_import}`), found {inner[1]!r}")
        to_gateway = any(inner[0] == "import" for inner, _ in children)
        if len(tokens) == 1:
            default_handles += 1
            last = children[-1][0] if children else []
            if to_gateway or any(inner[0] == "reverse_proxy" for inner, _ in children) \
                    or last[:1] != ["respond"] or last[-1:] != ["404"] or body[-1] != (tokens, children):
                errors.append(f"{label}: the catch-all `handle` must come last and only answer 404")
            continue
        if len(tokens) != 2 or not tokens[1].startswith("@"):
            errors.append(f"{label}: `handle` takes one named matcher, found {' '.join(tokens[1:])!r}")
            continue
        used.append(tokens[1])
        if tokens[1] not in matchers:
            errors.append(f"{label}: handle {tokens[1]} uses a matcher that is not defined above it")
        if to_gateway and children != want_handle:
            errors.append(f"{label}: handle {tokens[1]} must be exactly `import {upstream_import}`")
    if default_handles != 1:
        errors.append(f"{label}: exactly one catch-all `handle` is required, found {default_handles}")
    for name in sorted(set(used)):
        if used.count(name) != 1:
            errors.append(f"{label}: matcher {name} is handled {used.count(name)} times")
    for name, want in admin_matchers.items():
        if matchers.get(name) != want:
            errors.append(f"{label}: matcher {name} must be exactly {want}, found {matchers.get(name)}")
        handles = [c for t, c in body if t == ["handle", name]]
        if handles != [PROD_GATEWAY_HANDLE]:
            errors.append(f"{label}: exactly one `handle {name} {{ import gateway_upstream }}` is required")
    return errors


def _check_prod_caddyfile(label: str, caddyfile: str, want_top: list[str],
                          allow_regional_upstream: bool = False) -> tuple[dict[str, Any] | None, list[str]]:
    """The rules both prod Caddyfiles share: allowed directives, the exact
    top-level blocks and the gateway upstream(s). Returns the top-level
    blocks by name, or None when the structure is wrong."""
    try:
        tree = _parse_caddy_blocks(caddyfile)
    except ValueError as exc:
        return None, [f"{label}: {exc}"]
    errors: list[str] = []
    for tokens, _ in _walk(tree):
        if not tokens:
            continue
        # Caddy fills {file.*}, {env.*} and {$VAR} from the container: no
        # value may read files or the environment.
        if any(m in tok for tok in tokens for m in ("{file.", "{env.", "{$")):
            errors.append(f"{label}: {' '.join(tokens)!r}: file and environment placeholders are not allowed")
        if tokens[0] in ("log_credentials", "client_ip_headers", "trusted_proxies_strict", "log_skip"):
            errors.append(f"{label}: directive {tokens[0]!r} is not allowed")
        if tokens[0] == "output" and tokens != ["output", "discard"]:
            errors.append(f"{label}: logs may only `output discard`")
        if tokens[0] in ("path_regexp", "rewrite", "uri", "route", "handle_path", "try_files", "redir",
                         "not", "expression", "vars", "map", "invoke", "forward_auth", "trusted_proxies"):
            errors.append(f"{label}: directive {tokens[0]!r} is not allowed")
    uncommented = "\n".join(ln for ln in caddyfile.splitlines() if not ln.lstrip().startswith("#"))
    for forbidden in PROD_FORBIDDEN_ROUTE_STRINGS:
        if forbidden in uncommented.lower():
            errors.append(f"{label}: {forbidden} must not be named by any matcher")
    top = {" ".join(t): c for t, c in tree if t}
    if [" ".join(t) for t, _ in tree if t] != want_top or any(c is None for c in top.values()):
        errors.append(f"{label}: top-level blocks must be exactly the global options and {want_top}")
        return None, errors
    def _check_upstream_snippet(name: str, want_headers: list[list[str]]) -> list[tuple[list[str], Any]] | None:
        upstream = top[name]
        if len(upstream) != 1 or upstream[0][0] != ["reverse_proxy", PROD_GATEWAY_UPSTREAM] or upstream[0][1] is None:
            errors.append(f"{label}: {name} must hold exactly one `reverse_proxy {PROD_GATEWAY_UPSTREAM} {{...}}`")
            return None
        rp_body = upstream[0][1]
        for header in ("X-Forwarded-For", "X-Real-IP"):
            if [t for t, _ in rp_body if t[:2] == ["header_up", header]] != [["header_up", header, "{remote_host}"]]:
                errors.append(f"{label}: {name} must contain exactly `header_up {header} {{remote_host}}`")
        # Header names are case-insensitive and header_up takes +/- prefixes
        # and replace forms, so pin the whole header_up set, not single names.
        if [t for t, _ in rp_body if t[:1] == ["header_up"]] != want_headers:
            errors.append(f"{label}: {name} header_up lines must be exactly {want_headers}")
        return rp_body

    main_rp = _check_upstream_snippet("(gateway_upstream)", PROD_GATEWAY_HEADER_UP)
    want_proxy_count = 2 if allow_regional_upstream else 1
    if allow_regional_upstream:
        reg_rp = _check_upstream_snippet("(gateway_upstream_regional)", PROD_REGIONAL_GATEWAY_HEADER_UP)
        if main_rp is not None and reg_rp is not None:
            main_non_hdr = [item for item in main_rp if item[0][:1] != ["header_up"]]
            reg_non_hdr = [item for item in reg_rp if item[0][:1] != ["header_up"]]
            if main_non_hdr != reg_non_hdr:
                errors.append(f"{label}: (gateway_upstream_regional) must match (gateway_upstream) outside header_up")
    gateway_proxies = [t for t, _ in _walk(tree) if t[:1] == ["reverse_proxy"] and PROD_GATEWAY_UPSTREAM in t]
    if len(gateway_proxies) != want_proxy_count:
        which = "in (gateway_upstream) and (gateway_upstream_regional)" if allow_regional_upstream else "in (gateway_upstream)"
        errors.append(f"{label}: the gateway upstream must appear {want_proxy_count} time(s), {which}; found {len(gateway_proxies)}")
    return top, errors


def _caddy_path_match(pattern: str, path: str) -> bool:
    """Caddy's `path` matcher for the forms the prod templates use: exact,
    `prefix*`, `*suffix` and `*substring*`, compared case-insensitively."""
    p, q = pattern.lower(), path.lower()
    if p == "*":
        return True
    if p.startswith("*") and p.endswith("*") and len(p) > 1:
        return p[1:-1] in q
    if p.startswith("*"):
        return q.endswith(p[1:])
    if p.endswith("*"):
        return q.startswith(p[:-1])
    return p == q


def _route_path(body: list[tuple[list[str], Any]], path: str, method: str = "GET") -> str | None:
    """Which `handle` of a route block takes a request: the matcher name, ""
    for the catch-all, None when nothing matches. Named-matcher handles run in
    file order, the catch-all last."""
    matchers = {t[0]: _matcher_lines(t, c) or [] for t, c in body if t and t[0].startswith("@")}
    for tokens, _ in body:
        if tokens[:1] != ["handle"]:
            continue
        if len(tokens) == 1:
            return ""
        lines = matchers.get(tokens[1], [])
        if lines and all(
            any(_caddy_path_match(a, path) for a in line[1:]) if line[0] == "path"
            else method.upper() in (a.upper() for a in line[1:])
            for line in lines
        ):
            return tokens[1]
    return None


def check_prod_regional_routes(label: str, routes: list[tuple[list[str], Any]]) -> list[str]:
    """The regional site's routes: only the @regional_gateway allowlist
    reaches the gateway (via gateway_upstream_regional), everything else is
    the 404 catch-all."""
    errors = _check_prod_route_block(label, routes, {}, upstream_import="gateway_upstream_regional")
    named = {t[0]: _matcher_lines(t, c) for t, c in routes if t and t[0].startswith("@")}
    if named.get("@regional_gateway") != [["path", *PROD_REGIONAL_GATEWAY_PATHS]]:
        errors.append(f"{label}: @regional_gateway must be exactly `path {' '.join(PROD_REGIONAL_GATEWAY_PATHS)}`")
    if set(named) - {"@regional_gateway", "@models_list"}:
        errors.append(f"{label}: only @models_list and @regional_gateway may be defined, found {sorted(named)}")
    to_gateway = [t[1:] for t, c in routes if t[:1] == ["handle"] and c == PROD_REGIONAL_GATEWAY_HANDLE]
    if to_gateway != [["@regional_gateway"]]:
        errors.append(f"{label}: only @regional_gateway may reach the gateway, found {to_gateway}")
    if any(t[:1] == ["reverse_proxy"] for t, _ in _walk(routes)):
        errors.append(f"{label}: the regional site may not proxy anywhere but through gateway_upstream_regional")
    if any(t[:1] == ["import"] and t != ["import", "gateway_upstream_regional"] for t, _ in _walk(routes)):
        errors.append(f"{label}: the regional site may import only gateway_upstream_regional")
    handles = [t[1] if len(t) > 1 else "" for t, _ in routes if t[:1] == ["handle"]]
    if handles != ["@regional_gateway", ""]:
        errors.append(f"{label}: handles must be exactly @regional_gateway, then the 404 catch-all")
    for path in PROD_REGIONAL_MUST_404:
        for method in ("GET", "POST"):
            if _route_path(routes, path, method) == "@regional_gateway":
                errors.append(f"{label}: {method} {path} reaches the gateway; it must answer 404")
    for path in PROD_REGIONAL_MUST_FORWARD:
        if _route_path(routes, path) != "@regional_gateway":
            errors.append(f"{label}: GET {path} must reach the gateway")
    return errors


def _strict_sni_host_on(caddyfile: str) -> bool:
    """The global `servers :PROD_HTTPS_INTERNAL_PORT` block sets strict_sni_host on."""
    try:
        tree = _parse_caddy_blocks(caddyfile)
    except ValueError:
        return False
    glob = [c for t, c in tree if t == [] and c is not None]
    if len(glob) != 1:
        return False
    servers = [c for t, c in glob[0] if t == ["servers", f":{PROD_HTTPS_INTERNAL_PORT}"] and c is not None]
    return len(servers) == 1 and [t for t, _ in servers[0] if t[:1] == ["strict_sni_host"]] == [["strict_sni_host", "on"]]


def check_prod_caddy_routes(caddyfile: str, ops_caddyfile: str) -> list[str]:
    """Literal route rules for the two prod Caddyfile templates.

    The public TLS site forwards PROD_PUBLIC_GATEWAY_PATHS and the three
    PROD_PUBLIC_ADMIN_MATCHERS to the gateway; the regional site forwards
    the PROD_REGIONAL_GATEWAY_PATHS allowlist; the caddy-ops site (:8080)
    forwards /healthz and /admin/* only; everything else is 404 on all
    three. The TLS listener requires Host to equal the SNI."""
    label = "docker-compose.prod.yaml: Caddyfile"
    ops_label = "docker-compose.prod.yaml: ops Caddyfile"
    tls_site = f"@@TLS_DOMAIN@@:{PROD_HTTPS_INTERNAL_PORT}"
    instance_site = f"http://:{PUBLISHED_PORT}"
    top, errors = _check_prod_caddyfile(
        label, caddyfile,
        ["(gateway_upstream)", "(gateway_upstream_regional)", "(malibu_routes)", tls_site,
         "(malibu_regional_routes)", PROD_REGIONAL_SITE],
        allow_regional_upstream=True,
    )
    ops_top, ops_errors = _check_prod_caddyfile(ops_label, ops_caddyfile, ["(gateway_upstream)", instance_site])
    errors += ops_errors
    if not _strict_sni_host_on(caddyfile):
        errors.append(f"{label}: the global `servers :{PROD_HTTPS_INTERNAL_PORT}` block must set `strict_sni_host on`")
    for lbl, text, want in ((label, caddyfile, PROD_CADDY_GLOBAL), (ops_label, ops_caddyfile, PROD_OPS_CADDY_GLOBAL)):
        try:
            glob = [c for t, c in _parse_caddy_blocks(text) if t == []]
        except ValueError:
            glob = []
        if glob != [want]:
            errors.append(f"{lbl}: the global options block must be exactly {want}")
    if top is None or ops_top is None:
        return errors
    imports = [t for body in top.values() for t, _ in _walk(body) if t[:1] == ["import"]]
    if sorted(t[1:] for t in imports).count(["malibu_routes"]) != 1 or any(len(t) != 2 for t in imports):
        errors.append(f"{label}: malibu_routes must be imported exactly once, by the TLS site")
    if sorted(t[1:] for t in imports).count(["malibu_regional_routes"]) != 1:
        errors.append(f"{label}: malibu_regional_routes must be imported exactly once, by the regional site")
    if any(t[:1] == ["import"] and t[1:] != ["gateway_upstream"] for t, _ in _walk(top["(malibu_routes)"])):
        errors.append(f"{label}: (malibu_routes) may import only gateway_upstream")

    routes = top["(malibu_routes)"]
    errors += _check_prod_route_block(f"{label}: (malibu_routes)", routes, PROD_PUBLIC_ADMIN_MATCHERS)
    gateway_matcher = [_matcher_lines(t, c) for t, c in routes if t[:1] == ["@gateway"]]
    if gateway_matcher != [[["path", *PROD_PUBLIC_GATEWAY_PATHS]]]:
        errors.append(f"{label}: (malibu_routes) @gateway must be exactly `path {' '.join(PROD_PUBLIC_GATEWAY_PATHS)}`")
    if [c for t, c in routes if t == ["handle", "@gateway"]] != [PROD_GATEWAY_HANDLE]:
        errors.append(f"{label}: (malibu_routes) needs exactly one `handle @gateway {{ import gateway_upstream }}`")
    to_gateway = sorted(t[1] for t, c in routes if t[:1] == ["handle"] and len(t) == 2 and c == PROD_GATEWAY_HANDLE)
    want_to_gateway = sorted(["@gateway", *PROD_PUBLIC_ADMIN_MATCHERS])
    if to_gateway != want_to_gateway:
        errors.append(f"{label}: (malibu_routes) may forward only {want_to_gateway} to the gateway, found {to_gateway}")

    tls_body = top[tls_site]
    if [t for t, _ in tls_body] != [["tls"], ["import", "malibu_routes"]]:
        errors.append(f"{label}: the TLS site must hold exactly `tls {{...}}` and `import malibu_routes`")
    if tls_body and tls_body[0][0] == ["tls"]:
        want_tls = tls_body[0][1]
        regional_body = top[PROD_REGIONAL_SITE]
        if [t for t, _ in regional_body] != [["tls"], ["import", "malibu_regional_routes"]] \
                or regional_body[0][1] != want_tls:
            errors.append(f"{label}: the regional site must hold exactly the TLS site's `tls {{...}}` and "
                          "`import malibu_regional_routes`")
    errors += check_prod_regional_routes(f"{label}: (malibu_regional_routes)", top["(malibu_regional_routes)"])

    label = ops_label
    instance = ops_top[instance_site]
    if any(t == ["import", "malibu_routes"] for t, _ in _walk(instance)):
        errors.append(f"{label}: the :{PUBLISHED_PORT} site must not import malibu_routes")
    errors += _check_prod_route_block(f"{label}: :{PUBLISHED_PORT} site", instance, {"@operator": PROD_INSTANCE_MATCHER})
    if [t[0] for t, _ in instance] != ["log", "@operator", "handle", "handle"]:
        errors.append(f"{label}: the :{PUBLISHED_PORT} site must hold exactly log, @operator, its handle and the 404 handle")
    if [c for t, c in instance if t == ["log"]] != [[(["output", "discard"], None)]]:
        errors.append(f"{label}: the :{PUBLISHED_PORT} site must hold exactly `log {{ output discard }}`")
    return errors


def _global_grace_ok(caddyfile: str) -> bool:
    """The template opens with the global block (`{` ... `}` at column 0): it
    must hold `grace_period PROD_CADDY_GRACE_PERIOD` once, and no other line of the
    template may set grace_period."""
    lines = caddyfile.split("\n")
    if not lines or lines[0] != "{" or "}" not in lines:
        return False
    end = lines.index("}")
    want = f"    grace_period {PROD_CADDY_GRACE_PERIOD}"
    hits = [i for i, line in enumerate(lines) if line.strip().startswith("grace_period")]
    return len(hits) == 1 and 0 < hits[0] < end and lines[hits[0]] == want


CHILDGATE_DIR_PATH = "gateway/internal/childgate"
CHILDGATE_SOURCE_PATH = f"{CHILDGATE_DIR_PATH}/gate.go"
ATTESTED_CORE_COMMIT_LINE_RE = re.compile(r"^    # attested-core-commit: ([0-9a-f]{40})$", re.M)
IMAGE_SOURCE_COMMIT_LINE_RE = re.compile(r"^    # image-source-commit: ([0-9a-f]{40})$", re.M)
TEE_ROUTER_SERVICE_RE = re.compile(r"^  tee-router:\n((?:(?:    .*|[ \t]*)\n)*)", re.M)
CHILDGATE_PROVISIONAL_RE = re.compile(r"\bProvisional\s*=")
CHILDGATE_PROVISIONAL_FALSE_RE = re.compile(r"^const Provisional = false[ \t]*(?://.*)?$", re.M)
# pinned_gate_source returns this when the commit has the gate directory but no
# gate.go, so a moved or renamed gate is refused instead of passing as "no gate".
CHILDGATE_SOURCE_MISSING = ""


# A checkout to read pinned commits from when this script runs from an export
# without git history (deploy/tee/verify_app_compose.py sets it).
GIT_REPO_ENV = "CHECK_TEE_COMPOSE_GIT_REPO"


class PinnedCommitUnavailable(Exception):
    """The pinned commit object is not present in the local checkout."""


def pinned_gate_source(sha: str) -> str | None:
    """Return the child-safety gate source at a pinned commit, or None if the commit has no gate.

    A commit holds the gate when it has the gateway/internal/childgate
    directory. If that directory exists but gate.go does not, the result is
    CHILDGATE_SOURCE_MISSING. Raises PinnedCommitUnavailable when the commit
    object itself cannot be read (for example a shallow clone), so callers can
    fail closed.
    """

    git_repo = os.environ.get(GIT_REPO_ENV) or str(REPO_ROOT)

    def git(*args: str) -> subprocess.CompletedProcess[bytes]:
        return subprocess.run(["git", "-C", git_repo, *args], capture_output=True, check=False)

    try:
        if git("cat-file", "-e", f"{sha}^{{commit}}").returncode != 0:
            raise PinnedCommitUnavailable(sha)
        listed = git("ls-tree", sha, "--", CHILDGATE_DIR_PATH)
        if listed.returncode != 0:
            raise PinnedCommitUnavailable(sha)
        if not listed.stdout.strip():
            return None
        if git("cat-file", "-e", f"{sha}:{CHILDGATE_SOURCE_PATH}").returncode != 0:
            return CHILDGATE_SOURCE_MISSING
        shown = git("show", f"{sha}:{CHILDGATE_SOURCE_PATH}")
    except OSError as exc:
        raise PinnedCommitUnavailable(sha) from exc
    if shown.returncode != 0:
        raise PinnedCommitUnavailable(sha)
    return shown.stdout.decode("utf-8", "replace")


def tee_router_build_commits(compose_text: str) -> list[str]:
    """Return the commit(s) the compose's tee-router image is built from.

    An attested tee-router is built from `# attested-core-commit:`; a plain
    one from the `# image-source-commit:` line inside its own service block.
    A compose without a tee-router service gives no commit.
    """
    attested = ATTESTED_CORE_COMMIT_LINE_RE.findall(compose_text)
    if attested:
        return sorted(set(attested))
    blocks = TEE_ROUTER_SERVICE_RE.findall(compose_text)
    commits: set[str] = set()
    for block in blocks:
        commits.update(IMAGE_SOURCE_COMMIT_LINE_RE.findall(block))
    return sorted(commits)


def check_pinned_childgate(label: str, compose_text: str, services: Any) -> list[str]:
    """Refuse a tee-router build commit whose tee-router would answer every gated request 503.

    Only a compose that runs a tee-router is checked, and only the commit its
    tee-router image is built from. A compose without a tee-router (standby)
    has no route to gated chat. A commit without the gate directory is
    allowed. A commit with it is allowed only when gate.go declares exactly one
    `const Provisional = false` and this compose gives tee-router a non-empty
    TEE_ROUTER_CLASSIFIER_URL.
    """
    errors: list[str] = []
    router = services.get("tee-router") if isinstance(services, dict) else None
    if not isinstance(router, dict):
        return errors
    classifier_url = _env(router).get("TEE_ROUTER_CLASSIFIER_URL", "").strip()
    commits = tee_router_build_commits(compose_text)
    if not commits:
        errors.append(f"{label}: tee-router has no pinned build commit (`# attested-core-commit:` or an "
                      "`# image-source-commit:` line in its service), so its child-safety gate state cannot be verified")
    for sha in commits:
        try:
            source = pinned_gate_source(sha)
        except PinnedCommitUnavailable:
            errors.append(f"{label}: pinned commit {sha} is not available, so its child-safety gate state "
                          "cannot be verified; run the check from a checkout with full history (fetch-depth: 0)")
            continue
        if source is None:
            continue
        if source == CHILDGATE_SOURCE_MISSING:
            errors.append(f"{label}: pinned commit {sha} has {CHILDGATE_DIR_PATH} without {CHILDGATE_SOURCE_PATH}; "
                          "its gate state cannot be verified")
        else:
            provisional_false = (len(CHILDGATE_PROVISIONAL_RE.findall(source)) == 1
                                 and len(CHILDGATE_PROVISIONAL_FALSE_RE.findall(source)) == 1)
            if not provisional_false:
                errors.append(f"{label}: pinned commit {sha} has {CHILDGATE_SOURCE_PATH} without "
                              "`const Provisional = false`; its tee-router would refuse every gated request")
        if not classifier_url:
            errors.append(f"{label}: pinned commit {sha} has {CHILDGATE_SOURCE_PATH} but tee-router has no "
                          "non-empty TEE_ROUTER_CLASSIFIER_URL; its tee-router would refuse every gated request")
    return errors


def check_prod(
    prod_compose: dict[str, Any] | None,
    prod_compose_text: str,
    staging_compose: dict[str, Any] | None,
    prod_phala: dict[str, Any] | None,
    profile: bytes,
    require_pinned: bool = False,
    staging_compose_text: str = "",
) -> list[str]:
    """Validate deploy/tee/docker-compose.prod.yaml and deploy/tee/phala.prod.toml."""
    errors: list[str] = []
    staging_sources = set(re.findall(r"^    # image-source-commit: (\S+)$", staging_compose_text, re.M))
    staging_source = next(iter(staging_sources)) if len(staging_sources) == 1 else ""
    if not isinstance(prod_compose, dict):
        return ["docker-compose.prod.yaml: must parse to a YAML mapping"]
    if not isinstance(staging_compose, dict):
        return ["docker-compose.staging.yaml: must parse to a YAML mapping"]
    if not isinstance(prod_phala, dict):
        return ["phala.prod.toml: must parse to a TOML table"]
    profile_sha = hashlib.sha256(profile).hexdigest()
    if "\r" in prod_compose_text:
        errors.append("docker-compose.prod.yaml: carriage return (\\r) is not allowed")
    errors += check_ascii("docker-compose.prod.yaml", prod_compose_text)
    errors += check_dollars(prod_compose_text)
    if _typed(prod_phala) != _typed(CANONICAL_PROD_PHALA):
        errors.append("phala.prod.toml: differs from CANONICAL_PROD_PHALA (values or TOML types)")
    if prod_compose.get("name") != "malibu-tee-prod":
        errors.append("docker-compose.prod.yaml: top-level name must be 'malibu-tee-prod'")
    extra_top = set(prod_compose) - TOP_LEVEL_KEYS
    if extra_top:
        errors.append(f"docker-compose.prod.yaml: top-level keys not allowed: {sorted(extra_top)}")
    pin_state = prod_compose.get("x-malibu-pin-state")
    if pin_state not in ("pinned", "unpinned"):
        errors.append("docker-compose.prod.yaml: x-malibu-pin-state must be 'pinned' or 'unpinned'")
    pinned = pin_state == "pinned" or require_pinned
    if require_pinned and pin_state != "pinned":
        errors.append("docker-compose.prod.yaml: x-malibu-pin-state must be 'pinned' (--require-pinned)")

    services = prod_compose.get("services")
    staging_services = staging_compose.get("services")
    if not isinstance(services, dict) or set(services) != set(PROD_ALLOWED_KEYS):
        errors.append(f"docker-compose.prod.yaml: services must be exactly {sorted(PROD_ALLOWED_KEYS)}")
        return errors
    if not isinstance(staging_services, dict) or set(staging_services) != set(ALLOWED_KEYS):
        errors.append("docker-compose.staging.yaml: missing required services for prod image parity check")
        return errors

    attested = prod_is_attested(services)
    errors += check_pin_values(prod_compose_text, services, pinned, attested=attested)
    for name, svc in services.items():
        allowed = PROD_ALLOWED_KEYS[name] | ({"mem_limit"} if attested and name == "tee-router" else set())
        unknown = set(svc) - allowed if isinstance(svc, dict) else set()
        if unknown:
            errors.append(f"docker-compose.prod.yaml: {name}: keys not allowed: {sorted(unknown)}")
    for name, want in PROD_EXPECTED_COMMAND.items():
        if services[name].get("command") != want:
            errors.append(f"docker-compose.prod.yaml: {name}: command must be exactly {want}")
    if services["caddy"].get("command") != PROD_CADDY_COMMAND:
        errors.append(f"docker-compose.prod.yaml: caddy: command must be exactly {PROD_CADDY_COMMAND}")
    if services["caddy"].get("depends_on") != PROD_CADDY_DEPENDS_ON:
        errors.append(f"docker-compose.prod.yaml: caddy: depends_on must be exactly {PROD_CADDY_DEPENDS_ON} "
                      "(compose stops caddy before the gateway)")
    if _env(services["caddy"]) != PROD_CADDY_ENV:
        errors.append(f"docker-compose.prod.yaml: caddy: environment must be exactly {PROD_CADDY_ENV}")
    if _env(services["caddy-ops"]) != PROD_CADDY_OPS_ENV:
        errors.append(f"docker-compose.prod.yaml: caddy-ops: environment must be exactly {PROD_CADDY_OPS_ENV}")
    for svc_name, svc in services.items():
        bad_env = sorted(k for k in _env(svc) if PROD_FORBIDDEN_ENV_RE.match(k)) if isinstance(svc, dict) else []
        if bad_env:
            errors.append(f"docker-compose.prod.yaml: {svc_name}: environment may not set {bad_env}")
    if prod_config_init_sha256(services) != PROD_CONFIG_INIT_COMMAND_SHA256:
        errors.append("docker-compose.prod.yaml: config-init: command differs from the reviewed one "
                      f"(PROD_CONFIG_INIT_COMMAND_SHA256 {PROD_CONFIG_INIT_COMMAND_SHA256}); update it with "
                      "--print-expected prod-config-init-hash after review")
    if services["caddy-ops"].get("command") != PROD_CADDY_OPS_COMMAND:
        errors.append(f"docker-compose.prod.yaml: caddy-ops: command must be exactly {PROD_CADDY_OPS_COMMAND}")
    if services["caddy-ops"].get("depends_on") != PROD_CADDY_OPS_DEPENDS_ON:
        errors.append(f"docker-compose.prod.yaml: caddy-ops: depends_on must be exactly {PROD_CADDY_OPS_DEPENDS_ON} "
                      "(it never waits for the gateway)")
    if services["gateway"].get("depends_on") != PROD_GATEWAY_DEPENDS_ON:
        errors.append(f"docker-compose.prod.yaml: gateway: depends_on must be exactly {PROD_GATEWAY_DEPENDS_ON} "
                      "(compose stops the gateway before tee-router)")
    prod_caddyfile = (prod_compose.get("x-malibu-templates") or {}).get("caddyfile") or ""
    if not _global_grace_ok(prod_caddyfile):
        errors.append(f"docker-compose.prod.yaml: Caddyfile: `grace_period {PROD_CADDY_GRACE_PERIOD}` is required in the global block")
    templates_keys = set(prod_compose.get("x-malibu-templates") or {})
    if templates_keys != {"gateway_yaml", "caddyfile", "ops_caddyfile"}:
        errors.append("docker-compose.prod.yaml: x-malibu-templates must hold exactly gateway_yaml, caddyfile and "
                      "ops_caddyfile")
    errors += check_compose_escapes("docker-compose.prod.yaml", prod_compose_text)
    if "DSTACK_DOCKER_" in prod_compose_text or any("DSTACK_DOCKER_" in x for x in _parsed_strings(prod_compose)):
        errors.append("docker-compose.prod.yaml: DSTACK_DOCKER_* (registry login) must not reach any service")
    for bad_seed in FORBIDDEN_PEER_SEED_ENVS:
        pat = re.compile(rf"\b{re.escape(bad_seed)}\b")
        if pat.search(prod_compose_text) or any(pat.search(x) for x in _parsed_strings(prod_compose)):
            errors.append(f"docker-compose.prod.yaml: {bad_seed} is forbidden in TEE compose (use peer-key-init and _FILE)")
    for name, svc in services.items():
        if not isinstance(svc, dict):
            continue
        for key, value in _env(svc).items():
            if "${" not in value:
                continue
            optional = name == "db-import" or (name == "gateway" and key in GATEWAY_OPTIONAL_ENV)
            ref = (OPTIONAL_REF_RE if optional else REQUIRED_REF_RE).match(value)
            if not ref or ref.group("name") != key:
                errors.append(f"docker-compose.prod.yaml: {name}: environment {key} may only reference ${{{key}}}")
    got = prod_canonical_sha256(prod_compose, attested)
    if got != PROD_CANONICAL_SHA256:
        errors.append(f"docker-compose.prod.yaml: differs from the reviewed prod file: canonical sha256 {got}, "
                      f"PROD_CANONICAL_SHA256 is {PROD_CANONICAL_SHA256}. If the change is intended, set it in "
                      "scripts/check_tee_compose.py in the same PR (--print-expected prod-hash)")
    tr_env_raw = services["tee-router"].get("environment")
    if not attested and tr_env_raw != staging_services["tee-router"].get("environment"):
        errors.append("docker-compose.prod.yaml: tee-router: environment must equal staging's exactly")
    proof = tr_env_raw.get("TEE_ROUTER_BINARY_ZDR_PROOF_SHA256") if isinstance(tr_env_raw, dict) else None
    proof_lines = re.findall(r"^      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: \"?([0-9a-f]{64})\"?$", prod_compose_text, re.M)
    if not isinstance(proof, str) or proof_lines != [proof]:
        errors.append("docker-compose.prod.yaml: TEE_ROUTER_BINARY_ZDR_PROOF_SHA256 must be one line holding exactly "
                      "the parsed value")
    for svc_name in ("gateway", "tee-router", "caddy", "netns", "config-init", "db-import"):
        if attested and svc_name == "tee-router":
            continue  # the private attested image; checked by check_prod_attested
        if services[svc_name].get("image") != staging_services[svc_name].get("image"):
            errors.append(f"docker-compose.prod.yaml: {svc_name}.image must match docker-compose.staging.yaml")
    if services["caddy-ops"].get("image") != services["caddy"].get("image"):
        errors.append("docker-compose.prod.yaml: caddy-ops.image must match caddy.image")

    for name, svc in services.items():
        if svc.get("read_only") is not True:
            errors.append(f"docker-compose.prod.yaml: {name}: read_only must be true")
        if svc.get("privileged"):
            errors.append(f"docker-compose.prod.yaml: {name}: privileged must not be set")
        if svc.get("cap_drop") != ["ALL"]:
            errors.append(f"docker-compose.prod.yaml: {name}: cap_drop must be ['ALL']")
        cap_add = svc.get("cap_add")
        if name in ("caddy", "caddy-ops"):
            if cap_add != ["NET_BIND_SERVICE"]:
                errors.append(f"docker-compose.prod.yaml: {name}: cap_add must be ['NET_BIND_SERVICE']")
        elif cap_add is not None:
            errors.append(f"docker-compose.prod.yaml: {name}: cap_add is only allowed on caddy and caddy-ops")
        if name not in ("caddy", "caddy-ops", "netns") and svc.get("ports") is not None:
            errors.append(f"docker-compose.prod.yaml: {name}: only caddy, caddy-ops and netns (peer port) may publish ports")
        if svc.get("ipc") != "private":
            errors.append(f"docker-compose.prod.yaml: {name}: ipc must be 'private'")
        if svc.get("logging") != {"driver": "none"}:
            errors.append(f"docker-compose.prod.yaml: {name}: logging must be {{driver: none}}")
        if name in EXPECTED_ULIMITS and svc.get("ulimits") != EXPECTED_ULIMITS[name]:
            errors.append(f"docker-compose.prod.yaml: {name}: ulimits must be exactly {EXPECTED_ULIMITS[name]}")
        sec = svc.get("security_opt") or []
        if NNP not in sec:
            errors.append(f"docker-compose.prod.yaml: {name}: security_opt must include {NNP}")

    for name in ("caddy", "caddy-ops"):
        if services[name].get("user") != "65532:65532":
            errors.append(f"docker-compose.prod.yaml: {name}: user must be '65532:65532'")
    if services["caddy"].get("ports") != [f"443:{PROD_HTTPS_INTERNAL_PORT}"]:
        errors.append(f"docker-compose.prod.yaml: caddy: ports must be ['443:{PROD_HTTPS_INTERNAL_PORT}']")
    if services["caddy-ops"].get("ports") != [f"{PUBLISHED_PORT}:{PUBLISHED_PORT}"]:
        errors.append(f"docker-compose.prod.yaml: caddy-ops: ports must be ['{PUBLISHED_PORT}:{PUBLISHED_PORT}'] (never 443)")
    if services["caddy-ops"].get("networks") != {EDGE: {"ipv4_address": PROD_CADDY_OPS_IP}}:
        errors.append(f"docker-compose.prod.yaml: caddy-ops: networks must be {EDGE} at {PROD_CADDY_OPS_IP}")
    if (services["caddy-ops"].get("volumes") or []) != ["prod-config:/etc/caddy:ro"]:
        errors.append("docker-compose.prod.yaml: caddy-ops must mount only prod-config:/etc/caddy:ro (no certificates or keys)")
    # The gateway trusts X-Real-IP only from these two addresses
    # (proxy.trusted_cidrs): caddy elsewhere would make every buyer appear
    # as Caddy's own address.
    if services["caddy"].get("networks") != {EDGE: {"ipv4_address": CADDY_IP}}:
        errors.append(f"docker-compose.prod.yaml: caddy: networks must be {EDGE} at {CADDY_IP}")
    want_cidrs = f"\n  trusted_cidrs:\n    - {CADDY_IP}/32\n    - {PROD_CADDY_OPS_IP}/32\n\n"
    gw_text = (prod_compose.get("x-malibu-templates") or {}).get("gateway_yaml") or ""
    if gw_text.count("trusted_cidrs:") != 1 or want_cidrs not in gw_text:
        errors.append(f"docker-compose.prod.yaml: gateway_yaml proxy.trusted_cidrs must be exactly "
                      f"[{CADDY_IP}/32, {PROD_CADDY_OPS_IP}/32]")
    if (services["caddy"].get("volumes") or []) != PROD_CADDY_VOLUMES:
        errors.append(f"docker-compose.prod.yaml: caddy: volumes must be exactly {PROD_CADDY_VOLUMES}")
    for name, tmpfs in (("caddy", "/tmp:rw,noexec,nosuid,nodev,size=16m"), ("caddy-ops", "/tmp:rw,noexec,nosuid,nodev,size=4m")):
        if services[name].get("security_opt") != ["no-new-privileges:true"]:
            errors.append(f"docker-compose.prod.yaml: {name}: security_opt must be exactly ['no-new-privileges:true']")
        if services[name].get("tmpfs") != [tmpfs]:
            errors.append(f"docker-compose.prod.yaml: {name}: tmpfs must be exactly [{tmpfs!r}]")
    if _env(services["caddy"]).get("XDG_DATA_HOME") != "/var/lib/malibu-caddy-data":
        errors.append("docker-compose.prod.yaml: caddy: XDG_DATA_HOME must be '/var/lib/malibu-caddy-data'")
    if services["netns"].get("ports") != [f"{PEER_PORT}:{PEER_PORT}"]:
        errors.append(f"docker-compose.prod.yaml: netns: ports must be ['{PEER_PORT}:{PEER_PORT}']")
    if (services["netns"].get("volumes") or []) != ["peer-key:/run/malibu-peer:ro"]:
        errors.append("docker-compose.prod.yaml: netns must mount peer-key:/run/malibu-peer:ro to keep tmpfs alive after peer-key-init exits")
    if services["netns"].get("restart") != "unless-stopped":
        errors.append("docker-compose.prod.yaml: netns must set restart: unless-stopped")
    errors += _check_peer_key_init("docker-compose.prod.yaml", services)
    errors += _check_peer_key_volume("docker-compose.prod.yaml", prod_compose)
    if services["gateway"].get("network_mode") != "service:netns":
        errors.append("docker-compose.prod.yaml: gateway: network_mode must be 'service:netns'")
    prod_gw_env = _env(services["gateway"])
    for key, want in GATEWAY_LITERAL_ENV.items():
        if prod_gw_env.get(key) != want:
            errors.append(f"docker-compose.prod.yaml: gateway: {key} must be {want!r}")
    if prod_gw_env.get("MACPROVIDER_GATEWAY_REPLICATION_ROLE") != "auto":
        errors.append("docker-compose.prod.yaml: gateway must set MACPROVIDER_GATEWAY_REPLICATION_ROLE='auto' "
                      "(both CVMs run this file; neither may assume a role)")
    if prod_gw_env.get("MACPROVIDER_GATEWAY_STANDBY_LISTEN") != PROD_GATEWAY_UPSTREAM:
        errors.append(f"docker-compose.prod.yaml: gateway must set MACPROVIDER_GATEWAY_STANDBY_LISTEN='{PROD_GATEWAY_UPSTREAM}'")
    if prod_gw_env.get("MACPROVIDER_GATEWAY_PEER_URL") != "${MACPROVIDER_GATEWAY_PEER_URL:?required}":
        errors.append("docker-compose.prod.yaml: gateway must take MACPROVIDER_GATEWAY_PEER_URL from the environment")
    if prod_gw_env.get("MACPROVIDER_GATEWAY_PEER_LISTEN") != f"0.0.0.0:{PEER_PORT}":
        errors.append(f"docker-compose.prod.yaml: gateway must set MACPROVIDER_GATEWAY_PEER_LISTEN='0.0.0.0:{PEER_PORT}'")
    if prod_gw_env.get("MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE") != "/run/malibu-peer/seed":
        errors.append("docker-compose.prod.yaml: gateway must read peer seed from /run/malibu-peer/seed")
    if prod_gw_env.get("MACPROVIDER_GATEWAY_CADDY_DATA_DIR") != "/var/lib/malibu-caddy-data":
        errors.append("docker-compose.prod.yaml: gateway must set MACPROVIDER_GATEWAY_CADDY_DATA_DIR=/var/lib/malibu-caddy-data")
    if prod_gw_env.get("MACPROVIDER_GATEWAY_REQUIRE_EXISTING_DB") != "true":
        errors.append("docker-compose.prod.yaml: gateway must set MACPROVIDER_GATEWAY_REQUIRE_EXISTING_DB='true'")
    for name in STOP_GRACE_SERVICES:
        if services[name].get("stop_grace_period") != STOP_GRACE_PERIOD:
            errors.append(f"docker-compose.prod.yaml: {name}: stop_grace_period must be {STOP_GRACE_PERIOD!r}")
    for name, svc in services.items():
        if isinstance(svc, dict) and "stop_signal" in svc:
            errors.append(f"docker-compose.prod.yaml: {name}: stop_signal must not be set")
        if name not in STOP_GRACE_SERVICES and isinstance(svc, dict) and "stop_grace_period" in svc:
            errors.append(f"docker-compose.prod.yaml: {name}: stop_grace_period is only allowed on {list(STOP_GRACE_SERVICES)}")
    if services["tee-router"].get("network_mode") != "service:netns":
        errors.append("docker-compose.prod.yaml: tee-router: network_mode must be 'service:netns'")
    if services["config-init"].get("network_mode") != "none":
        errors.append("docker-compose.prod.yaml: config-init: network_mode must be 'none'")
    db_vols = services["db-import"].get("volumes") or []
    if any(tok in str(v) for v in db_vols for tok in ("caddy-mtls", "dstack.sock", "peer-key", "caddy-data")):
        errors.append("docker-compose.prod.yaml: db-import must never mount caddy-mtls, dstack.sock, peer-key, or caddy-data")
    if "caddy-data:/var/lib/malibu-caddy-data" not in (services["caddy"].get("volumes") or []):
        errors.append("docker-compose.prod.yaml: caddy must mount caddy-data:/var/lib/malibu-caddy-data for ACME cert persistence")
    if "caddy-mtls:/etc/caddy-mtls:ro" not in (services["caddy"].get("volumes") or []):
        errors.append("docker-compose.prod.yaml: caddy must mount caddy-mtls:/etc/caddy-mtls:ro")
    for svc_name, svc in services.items():
        svols = svc.get("volumes") or []
        if svc_name not in ("config-init", "caddy") and any("caddy-mtls" in str(v) for v in svols):
            errors.append(f"docker-compose.prod.yaml: {svc_name} must not mount caddy-mtls")
        if svc_name not in ("tee-router", "peer-key-init") and any("dstack.sock" in str(v) for v in svols):
            errors.append(f"docker-compose.prod.yaml: {svc_name} must not mount dstack.sock")
        if svc_name not in ("netns", "peer-key-init", "gateway") and any("peer-key" in str(v) for v in svols):
            errors.append(f"docker-compose.prod.yaml: {svc_name} must not mount peer-key")
        if svc_name not in ("gateway", "db-import") and any("gateway-data" in str(v) for v in svols):
            errors.append(f"docker-compose.prod.yaml: {svc_name} must not mount gateway-data")
        if svc_name == "peer-key-init":
            continue
        if any(isinstance(v, dict) and str(v.get("source", "")).rstrip("/") in ("/var/run", "/run", "/") for v in svols):
            errors.append(f"docker-compose.prod.yaml: {svc_name} must not bind-mount a parent directory of dstack.sock")

    tr_vols = services["tee-router"].get("volumes") or []
    if tr_vols != [{"type": "bind", "source": DSTACK_SOCKET, "target": DSTACK_SOCKET, "read_only": True}]:
        errors.append("docker-compose.prod.yaml: tee-router must mount only /var/run/dstack.sock read-only")
    tr_env = _env(services["tee-router"])
    if tr_env.get("TEE_ROUTER_BOUNDARY") != "tee":
        errors.append("docker-compose.prod.yaml: tee-router TEE_ROUTER_BOUNDARY must be 'tee'")
    if tr_env.get("TEE_ROUTER_CONFINEMENT_HASH") != profile_sha:
        errors.append("docker-compose.prod.yaml: tee-router TEE_ROUTER_CONFINEMENT_HASH mismatch")
    if tr_env.get("TEE_ROUTER_REQUIRE_EHBP") != "true" or tr_env.get("TEE_ROUTER_STRICT_ZDR") != "true":
        errors.append("docker-compose.prod.yaml: tee-router must require EHBP and strict ZDR")
    if f"seccomp:{SECCOMP_PATH}" not in (services["tee-router"].get("security_opt") or []):
        errors.append(f"docker-compose.prod.yaml: tee-router must apply seccomp:{SECCOMP_PATH}")

    templates = prod_compose.get("x-malibu-templates") or {}
    gw_tmpl = templates.get("gateway_yaml", "")
    cf_tmpl = templates.get("caddyfile", "")
    if "$" in gw_tmpl or "$" in cf_tmpl or "$" in templates.get("ops_caddyfile", ""):
        errors.append("docker-compose.prod.yaml: templates must not contain '$'")
    ci_svc = services["config-init"]
    ci_env = _env(ci_svc)
    if ci_env.get("GATEWAY_YAML_TEMPLATE") != gw_tmpl or ci_env.get("CADDYFILE_TEMPLATE") != cf_tmpl \
            or ci_env.get("OPS_CADDYFILE_TEMPLATE") != templates.get("ops_caddyfile"):
        errors.append("docker-compose.prod.yaml: config-init templates must equal x-malibu-templates anchors")
    ci_vols = ci_svc.get("volumes") or []
    if "prod-config:/out" not in ci_vols:
        errors.append("docker-compose.prod.yaml: config-init must mount prod-config:/out")
    ci_cmd = " ".join(str(x) for x in (ci_svc.get("command") or [])) if isinstance(ci_svc.get("command"), list) else str(ci_svc.get("command") or "")
    if "$$GATEWAY_YAML_TEMPLATE" not in ci_cmd or "/gateway.yaml" not in ci_cmd:
        errors.append("docker-compose.prod.yaml: config-init must render GATEWAY_YAML_TEMPLATE to gateway.yaml")
    regional_guard = ('case "$$(printf \'%s\' "$$TLS_DOMAIN" | tr \'A-Z\' \'a-z\')" in '
                      f'{PROD_REGIONAL_SITE.split(":")[0]}) fail "TLS_DOMAIN must not be the regional API hostname" ;; esac')
    if regional_guard not in ci_cmd:
        errors.append("docker-compose.prod.yaml: config-init must refuse a TLS_DOMAIN equal to the regional hostname")
    mtls_chmods = re.findall(r'chmod\s+([0-7]{3,4})\s+"?\$\$mtls/', ci_cmd)
    if mtls_chmods != ["0444"] or 'chmod 0444 "$$mtls/.client.crt.tmp" "$$mtls/.client.key.tmp"' not in ci_cmd:
        errors.append("docker-compose.prod.yaml: config-init must write caddy-mtls creds with mode 0444 for nonroot caddy")
    gw_vols = services["gateway"].get("volumes") or []
    if "prod-config:/etc/malibu:ro" not in gw_vols:
        errors.append("docker-compose.prod.yaml: gateway must mount prod-config:/etc/malibu:ro")
    if "gateway-data:/var/lib/malibu-gateway" not in gw_vols:
        errors.append("docker-compose.prod.yaml: gateway must mount gateway-data:/var/lib/malibu-gateway rw")
    if "peer-key:/run/malibu-peer:ro" not in gw_vols:
        errors.append("docker-compose.prod.yaml: gateway must mount peer-key:/run/malibu-peer:ro")
    if "caddy-data:/var/lib/malibu-caddy-data" not in gw_vols:
        errors.append("docker-compose.prod.yaml: gateway must mount caddy-data:/var/lib/malibu-caddy-data rw for C1 certs")
    prod_vols = prod_compose.get("volumes") or {}
    if not isinstance(prod_vols, dict) or set(prod_vols) != {"prod-config", "caddy-mtls", "caddy-data", "gateway-data", "peer-key"}:
        errors.append("docker-compose.prod.yaml: top-level volumes must be exactly ['caddy-data', 'caddy-mtls', 'gateway-data', 'peer-key', 'prod-config']")
    else:
        if prod_vols.get("prod-config") is not None or prod_vols.get("caddy-mtls") is not None:
            errors.append("docker-compose.prod.yaml: prod-config and caddy-mtls must have no driver/name overrides")
        if prod_vols.get("gateway-data") != SHARED_GATEWAY_DATA_VOLUME:
            errors.append(f"docker-compose.prod.yaml: volumes.gateway-data must be exactly {SHARED_GATEWAY_DATA_VOLUME}")
        if prod_vols.get("caddy-data") != SHARED_CADDY_DATA_VOLUME:
            errors.append(f"docker-compose.prod.yaml: volumes.caddy-data must be exactly {SHARED_CADDY_DATA_VOLUME}")
    for required_cf in (
        f"https_port {PROD_HTTPS_INTERNAL_PORT}",
        f"servers :{PROD_HTTPS_INTERNAL_PORT} {{",
        f"@@TLS_DOMAIN@@:{PROD_HTTPS_INTERNAL_PORT} {{",
        f"{PROD_REGIONAL_SITE} {{",
        f"alt_tlsalpn_port {PROD_HTTPS_INTERNAL_PORT}",
        "disable_http_challenge",
        "fallback_policy require",
        "output discard",
        "/_relay/*",
        "/v1/stats/router.json",
        "path /v1/stats/router.json /v1/verify/models.json",
        "/ws/provider",
        "tls_client_auth /etc/caddy-mtls/client.crt /etc/caddy-mtls/client.key",
    ):
        if required_cf not in cf_tmpl:
            errors.append(f"docker-compose.prod.yaml: caddyfile template missing {required_cf!r}")
    errors += check_prod_caddy_routes(cf_tmpl, templates.get("ops_caddyfile", ""))
    for required_gw in (
        "bind_address: 172.30.250.3",
        "port: 9443",
        "- 172.30.250.2/32",
        f"- {PROD_CADDY_OPS_IP}/32",
        "github_oauth_enabled: true",
        "client_id: env:GITHUB_OAUTH_CLIENT_ID",
        "client_secret: env:GITHUB_OAUTH_CLIENT_SECRET",
        "cache_key_secret: env:MALIBU_ROUTER_CACHE_SECRET",
        "require_settlement_trailers: true",
        "monthly_budget_usd: @@CAPACITY_MONTHLY_BUDGET_USD@@",
        "projected_cost_tier1_percent: @@CAPACITY_TIER1_PERCENT@@",
        "@@WHOLESALE_ACCOUNT_IDS_YAML@@",
        "@@CONCURRENCY_EXEMPT_IDS_YAML@@",
    ):
        if required_gw not in gw_tmpl:
            errors.append(f"docker-compose.prod.yaml: gateway_yaml template missing {required_gw!r}")

    # SPEC-056: parse gateway_yaml strictly (rejecting duplicate keys and nested
    # decoys) and enforce disabled seller_marketplace.
    gw_cfg, gw_cfg_errs = _extract_gw_template_cfg(gw_tmpl, "docker-compose.prod.yaml")
    errors += gw_cfg_errs
    if isinstance(gw_cfg, dict):
        errors += _check_disabled_seller_marketplace("docker-compose.prod.yaml", gw_cfg, gw_tmpl)

        errors += _check_admin_keys_block("docker-compose.prod.yaml", gw_cfg)
        if _dig(gw_cfg, ("support", "grant_token")) != "env:MALIBU_SUPPORT_GRANT_TOKEN":
            errors.append("docker-compose.prod.yaml: gateway_yaml support.grant_token must be 'env:MALIBU_SUPPORT_GRANT_TOKEN'")

        aa_cfg = _dig(gw_cfg, ("features", "app_attest_guest"))
        if aa_cfg is not None:
            if not isinstance(aa_cfg, dict):
                errors.append("docker-compose.prod.yaml: features.app_attest_guest must be a mapping")
            else:
                allow_dev = aa_cfg.get("allow_development")
                if allow_dev is not None and allow_dev is not False:
                    errors.append("docker-compose.prod.yaml: features.app_attest_guest.allow_development must be false or absent")
                app_ids = aa_cfg.get("app_ids")
                if app_ids is not None and app_ids != "env:APPATTEST_GUEST_APP_IDS":
                    errors.append("docker-compose.prod.yaml: features.app_attest_guest.app_ids must be 'env:APPATTEST_GUEST_APP_IDS'")
                aa_enabled = aa_cfg.get("enabled")
                if aa_enabled is not None and not isinstance(aa_enabled, bool):
                    errors.append("docker-compose.prod.yaml: features.app_attest_guest.enabled must be a boolean")
                if aa_enabled is True:
                    if app_ids is None:
                        errors.append("docker-compose.prod.yaml: features.app_attest_guest.app_ids must be 'env:APPATTEST_GUEST_APP_IDS' when enabled")
                    if aa_cfg.get("unfunded_accounts") is not True:
                        errors.append("docker-compose.prod.yaml: features.app_attest_guest.unfunded_accounts must be true when enabled")

        auth_cfg = gw_cfg.get("auth")
        if not isinstance(auth_cfg, dict) or auth_cfg.get("google_oauth_enabled") is not True:
            errors.append("docker-compose.prod.yaml: gateway_yaml auth.google_oauth_enabled must be true")
        else:
            oauth_cfg = auth_cfg.get("oauth")
            cb_list = oauth_cfg.get("callback_allowlist") if isinstance(oauth_cfg, dict) else None
            want_callbacks = {
                "https://api.malibu.tech/auth/github/callback",
                "https://api.malibu.tech/auth/google/callback",
            }
            if not isinstance(cb_list, list) or len(cb_list) != len(want_callbacks) or set(cb_list) != want_callbacks:
                errors.append(
                    "docker-compose.prod.yaml: auth.oauth.callback_allowlist must be exactly the GitHub and Google prod callbacks"
                )
            want_google_cfg = {
                "client_id": "env:GOOGLE_OAUTH_CLIENT_ID",
                "client_secret": "env:GOOGLE_OAUTH_CLIENT_SECRET",
                "authorize_url": "https://accounts.google.com/o/oauth2/v2/auth",
                "token_url": "https://oauth2.googleapis.com/token",
                "userinfo_url": "https://openidconnect.googleapis.com/v1/userinfo",
            }
            google_cfg = oauth_cfg.get("google") if isinstance(oauth_cfg, dict) else None
            if google_cfg != want_google_cfg:
                errors.append("docker-compose.prod.yaml: auth.oauth.google must match expected production OAuth config")

        quotas_cfg = gw_cfg.get("quotas")
        if not isinstance(quotas_cfg, dict):
            errors.append("docker-compose.prod.yaml: gateway_yaml template missing 'quotas:'")
        else:
            for quota_key in (
                "google_signup_accounts_per_ip_per_day",
                "google_signup_accounts_per_subnet_per_day",
                "google_signup_global_per_day",
            ):
                quota_val = quotas_cfg.get(quota_key)
                if type(quota_val) is not int or quota_val <= 0:
                    errors.append(f"docker-compose.prod.yaml: quotas.{quota_key} must be a positive int")

        # The prod image job cap is measured in the template
        # (not the unmeasured models fragment) and at least 16, so one account
        # gets 4 slots (the gateway gives an account a quarter of the cap, at
        # most 4).
        rb_cfg = gw_cfg.get("router_backend")
        img_cap = rb_cfg.get("image_max_concurrency") if isinstance(rb_cfg, dict) else None
        if type(img_cap) is not int or not PROD_IMAGE_MAX_CONCURRENCY_MIN <= img_cap <= IMAGE_MAX_CONCURRENCY_LIMIT:
            errors.append(
                "docker-compose.prod.yaml: router_backend.image_max_concurrency must be an int in "
                f"[{PROD_IMAGE_MAX_CONCURRENCY_MIN}, {IMAGE_MAX_CONCURRENCY_LIMIT}]"
            )
        # The voice caps are optional (the gateway has defaults) but, when
        # set, must stay inside what the gateway accepts at startup.
        for cap, most in (("audio_max_concurrency", 16), ("realtime_max_sessions", 128)):
            val = rb_cfg.get(cap) if isinstance(rb_cfg, dict) else None
            if val is not None and (type(val) is not int or not 1 <= val <= most):
                errors.append(f"docker-compose.prod.yaml: router_backend.{cap} must be an int in [1, {most}]")
    sealed_only = _dig(gw_cfg, ("features", "ehbp", "tee_sealed_only")) if isinstance(gw_cfg, dict) else None
    if attested:
        errors += check_prod_attested(services, prod_compose_text, sealed_only,
                                      _env(staging_services["tee-router"]).get("TEE_ROUTER_BINARY_ZDR_PROOF_SHA256", ""),
                                      staging_source)
    elif sealed_only is not None and sealed_only is not False:
        errors.append("docker-compose.prod.yaml: features.ehbp.tee_sealed_only may only be on with the "
                      "attested-upstream tee-router (it is turned on together with it)")
    if PROD_FRAGMENT_IMAGE_CAP_GUARD not in ci_cmd:
        errors.append("docker-compose.prod.yaml: config-init must drop image_max_concurrency from the models fragment")
    if PASS_FRAGMENT_REFUSAL_GUARD not in ci_cmd:
        errors.append(
            "docker-compose.prod.yaml: config-init must refuse pass_replica_count/pass_abuse_scoring "
            "in the models fragment"
        )
    if not all(guard in ci_cmd for guard in PROD_FRAGMENT_SEALED_ROUTE_GUARDS):
        errors.append("docker-compose.prod.yaml: config-init must refuse a models fragment that sends sealed requests "
                      "anywhere but http://127.0.0.1:18443")

    gateway_only_env_names = (
        "GOOGLE_OAUTH_CLIENT_ID",
        "GOOGLE_OAUTH_CLIENT_SECRET",
        "MALIBU_SUPPORT_WEBHOOK_URL",
        "MALIBU_SUPPORT_WEBHOOK_SECRET",
        "MALIBU_SUPPORT_AGENT_TOKEN",
        "MALIBU_SUPPORT_APPROVER_TOKEN",
        "MALIBU_SUPPORT_GRANT_TOKEN",
        "APPATTEST_GUEST_APP_IDS",
        *ADMIN_KEY_ENV.values(),
    )
    for env_name in gateway_only_env_names:
        want_ref = f"${{{env_name}:?required}}"
        if prod_gw_env.get(env_name) != want_ref:
            errors.append(f"docker-compose.prod.yaml: gateway: {env_name} must be {want_ref!r}")
    for other_name, other_svc in services.items():
        if other_name == "gateway":
            continue
        other_env = _env(other_svc)
        for env_name in gateway_only_env_names:
            if env_name in other_env:
                errors.append(f"docker-compose.prod.yaml: {other_name}: must not receive {env_name}")
    errors += _check_seller_env_absent(
        "docker-compose.prod.yaml",
        services,
        gw_cfg,
        gw_tmpl=gw_tmpl,
        extra_templates={k: v for k, v in templates.items() if k != "gateway_yaml" and isinstance(v, str)},
    )
    errors += _check_retire_databases_env("docker-compose.prod.yaml", services, require_seller=True)
    errors += _check_remove_retired_env("docker-compose.prod.yaml", services)
    errors += check_pinned_childgate("docker-compose.prod.yaml", prod_compose_text, services)
    return errors


# Retired seller marketplace env vars: while seller_marketplace.enabled is
# false, no service or measured template may reference any MALIBU_SELLER_* var.
DISABLED_SELLER_ENV_NAMES = (
    "MALIBU_SELLER_VAULT_KEK",
    "MALIBU_SELLER_VAULT_KEK_PREVIOUS",
    "MALIBU_SELLER_VAULT_FINGERPRINT_KEK",
    "MALIBU_SELLER_EGRESS_PROXY_URL",
    "MALIBU_SELLER_PARTNER_ACCOUNTS",
)
DISABLED_SELLER_ENV_RE = re.compile(r"MALIBU_SELLER_[A-Z0-9_]+")
RETIRE_DATABASES_ENV_NAME = "MACPROVIDER_GATEWAY_REPLICATION_RETIRE_DATABASES"
REMOVE_RETIRED_ENV_NAME = "MACPROVIDER_GATEWAY_REPLICATION_REMOVE_RETIRED_DATABASES"
REPLICA_DB_NAME_RE = re.compile(r"^[a-z0-9][a-z0-9_-]*$")
TEMPLATE_ENV_KEYS = {"GATEWAY_YAML_TEMPLATE", "CADDYFILE_TEMPLATE", "OPS_CADDYFILE_TEMPLATE"}


def _has_nested_seller_marketplace(node: Any) -> bool:
    if isinstance(node, dict):
        for k, v in node.items():
            if k == "seller_marketplace" or _has_nested_seller_marketplace(v):
                return True
    elif isinstance(node, list):
        return any(_has_nested_seller_marketplace(item) for item in node)
    return False


def _check_disabled_seller_marketplace(label: str, gw_cfg: dict[str, Any], gw_tmpl: str = "") -> list[str]:
    errors: list[str] = []
    sm_cfg = gw_cfg.get("seller_marketplace")
    if not isinstance(sm_cfg, dict):
        errors.append(f"{label}: gateway_yaml template missing 'seller_marketplace:'")
    else:
        if sm_cfg.get("enabled") is not False:
            errors.append(f"{label}: seller_marketplace must include 'enabled: false'")
        elif gw_tmpl:
            sm_match = re.search(r"^seller_marketplace:[ \t]*\n((?:[ \t]+.*\n?|\s*\n)*)", gw_tmpl, re.M)
            if sm_match and not re.search(r"^[ \t]+enabled:[ \t]+false[ \t]*(?:#.*)?$", sm_match.group(1), re.M):
                errors.append(f"{label}: seller_marketplace.enabled must be the literal boolean 'false'")
        extra_keys = sorted(k for k in sm_cfg if k != "enabled")
        for extra_key in extra_keys:
            if extra_key == "allow_shared_egress":
                errors.append(f"{label}: seller_marketplace must not set allow_shared_egress while disabled")
            elif extra_key == "self_serve":
                errors.append(f"{label}: seller_marketplace must not set self_serve while disabled")
            else:
                errors.append(f"{label}: seller_marketplace must not set {extra_key!r} while disabled")
        if _has_nested_seller_marketplace(sm_cfg):
            errors.append(f"{label}: nested seller_marketplace not allowed under 'seller_marketplace'")
    for top_k, top_v in gw_cfg.items():
        if top_k != "seller_marketplace" and _has_nested_seller_marketplace(top_v):
            errors.append(f"{label}: nested seller_marketplace not allowed under {top_k!r}")
    return errors


def _check_seller_env_absent(
    label: str,
    services: dict[str, Any],
    gw_cfg: dict[str, Any] | None,
    gw_tmpl: str = "",
    extra_templates: dict[str, str] | None = None,
) -> list[str]:
    errors: list[str] = []
    for svc_name, svc in services.items():
        if not isinstance(svc, dict):
            continue
        raw_env = svc.get("environment")
        entries: list[tuple[str, str]] = []
        if isinstance(raw_env, list):
            for item in raw_env:
                k, _, v = str(item).partition("=")
                entries.append((k, v))
        else:
            entries = list(_env(svc).items())
        for key, value in entries:
            m_key = DISABLED_SELLER_ENV_RE.search(key)
            if m_key:
                errors.append(
                    f"{label}: {svc_name}: must not receive {m_key.group(0)} while seller_marketplace.enabled is false"
                )
                continue
            if svc_name == "config-init" and key in TEMPLATE_ENV_KEYS:
                continue
            m_val = DISABLED_SELLER_ENV_RE.search(value)
            if m_val:
                errors.append(
                    f"{label}: {svc_name}: environment {key} must not reference {m_val.group(0)} while seller_marketplace.enabled is false"
                )
    if isinstance(gw_cfg, dict):
        for s in _parsed_strings(gw_cfg):
            m = DISABLED_SELLER_ENV_RE.search(s)
            if m:
                errors.append(
                    f"{label}: gateway_yaml must not reference {m.group(0)} while seller_marketplace.enabled is false"
                )
        if gw_tmpl:
            for token in re.findall(r"@@([^@\n]+)@@", gw_tmpl):
                m = DISABLED_SELLER_ENV_RE.search(token)
                if m:
                    errors.append(
                        f"{label}: gateway_yaml placeholder must not reference {m.group(0)} while seller_marketplace.enabled is false"
                    )
    elif gw_tmpl:
        for line in gw_tmpl.splitlines():
            if line.lstrip().startswith("#"):
                continue
            m = DISABLED_SELLER_ENV_RE.search(line)
            if m:
                errors.append(
                    f"{label}: gateway_yaml must not reference {m.group(0)} while seller_marketplace.enabled is false"
                )
    if extra_templates:
        for tmpl_name, tmpl_text in extra_templates.items():
            m = DISABLED_SELLER_ENV_RE.search(tmpl_text)
            if m:
                errors.append(
                    f"{label}: template {tmpl_name!r} must not reference {m.group(0)} while seller_marketplace.enabled is false"
                )
    return errors


def _parse_retire_env_value(raw: str) -> tuple[list[str], list[str]]:
    """Parse a comma-separated retire DB list strictly (stricter than Go:
    rejects empty/whitespace-only values, leading/trailing/control whitespace,
    and duplicate names)."""
    errors: list[str] = []
    if not raw.strip():
        return [], ["must not be empty"]
    if raw != raw.strip() or any(ch in raw for ch in ("\n", "\r", "\t", "\u00a0")):
        return [], ["must not contain leading/trailing/control whitespace"]
    seen: set[str] = set()
    names: list[str] = []
    for part in raw.split(","):
        name = part.strip()
        if not name:
            errors.append("contains an empty database name")
        elif any(ch.isspace() for ch in name):
            errors.append(f"invalid database name {name!r}")
        elif not REPLICA_DB_NAME_RE.fullmatch(name):
            errors.append(f"invalid database name {name!r}")
        elif name == "gateway":
            errors.append("must not contain 'gateway'")
        elif name in seen:
            errors.append(f"contains duplicate database name {name!r}")
        else:
            seen.add(name)
            names.append(name)
    return names, errors


def _check_retire_databases_env(label: str, services: dict[str, Any], require_seller: bool = False) -> list[str]:
    errors: list[str] = []
    for other_name, other_svc in services.items():
        if other_name == "gateway" or not isinstance(other_svc, dict):
            continue
        other_raw = other_svc.get("environment")
        if isinstance(other_raw, list):
            if any(str(item).partition("=")[0] == RETIRE_DATABASES_ENV_NAME for item in other_raw):
                errors.append(f"{label}: {other_name}: must not receive {RETIRE_DATABASES_ENV_NAME}")
        elif RETIRE_DATABASES_ENV_NAME in _env(other_svc):
            errors.append(f"{label}: {other_name}: must not receive {RETIRE_DATABASES_ENV_NAME}")
    gw_svc = services.get("gateway")
    if not isinstance(gw_svc, dict):
        return errors
    gw_raw_env = gw_svc.get("environment")
    raw: str | None = None
    if isinstance(gw_raw_env, list):
        matches: list[Any] = []
        for item in gw_raw_env:
            if not isinstance(item, str):
                k = str(item).partition("=")[0]
                if k == RETIRE_DATABASES_ENV_NAME:
                    errors.append(f"{label}: gateway: {RETIRE_DATABASES_ENV_NAME} must be a string")
                    return errors
                continue
            k, sep, v = item.partition("=")
            if k == RETIRE_DATABASES_ENV_NAME:
                if not sep:
                    errors.append(f"{label}: gateway: {RETIRE_DATABASES_ENV_NAME} must be a KEY=VALUE string")
                    return errors
                matches.append(v)
        if len(matches) > 1:
            errors.append(f"{label}: gateway: duplicate {RETIRE_DATABASES_ENV_NAME} entries in environment list")
            return errors
        if matches:
            raw = matches[0]
    elif isinstance(gw_raw_env, dict):
        if RETIRE_DATABASES_ENV_NAME in gw_raw_env:
            raw_val = gw_raw_env[RETIRE_DATABASES_ENV_NAME]
            if not isinstance(raw_val, str):
                errors.append(f"{label}: gateway: {RETIRE_DATABASES_ENV_NAME} must be a string")
                return errors
            raw = raw_val
    elif gw_raw_env is not None:
        errors.append(f"{label}: gateway: environment must be a mapping or list")
        return errors
    if raw is None:
        if require_seller:
            errors.append(
                f"{label}: gateway: {RETIRE_DATABASES_ENV_NAME} must include 'seller' while seller_marketplace.enabled is false"
            )
        return errors
    names, parse_errs = _parse_retire_env_value(raw)
    for err in parse_errs:
        errors.append(f"{label}: gateway: {RETIRE_DATABASES_ENV_NAME} {err}")
    if require_seller and "seller" not in names and not parse_errs:
        errors.append(
            f"{label}: gateway: {RETIRE_DATABASES_ENV_NAME} must include 'seller' while seller_marketplace.enabled is false"
        )
    return errors


def _check_remove_retired_env(label: str, services: dict[str, Any]) -> list[str]:
    """The gateway refuses to start with a bad value; find it before a deploy."""
    errors: list[str] = []
    for name, svc in services.items():
        env = svc.get("environment") if isinstance(svc, dict) else None
        if isinstance(env, dict):
            values = [env[REMOVE_RETIRED_ENV_NAME]] if REMOVE_RETIRED_ENV_NAME in env else []
        else:
            values = [
                str(item).partition("=")[2] for item in env or [] if str(item).partition("=")[0] == REMOVE_RETIRED_ENV_NAME
            ]
        if not values:
            continue
        if name != "gateway":
            errors.append(f"{label}: {name}: must not receive {REMOVE_RETIRED_ENV_NAME}")
        elif values != ["seller"]:
            errors.append(f"{label}: gateway: {REMOVE_RETIRED_ENV_NAME} must be the string 'seller'")
        else:
            retired, _ = _parse_retire_env_value(str(_env(svc).get(RETIRE_DATABASES_ENV_NAME, "")))
            if "seller" not in retired:
                errors.append(f"{label}: gateway: {REMOVE_RETIRED_ENV_NAME} needs 'seller' in {RETIRE_DATABASES_ENV_NAME}")
    return errors


# The gateway's operator keys, one per scope (SPEC-006-R042): each is its own
# encrypted env value, required on the gateway service only.
ADMIN_KEY_ENV = {
    "operator_key": "GATEWAY_ADMIN_KEY",
    "replication_key": "GATEWAY_REPLICATION_KEY",
    "read_key": "GATEWAY_ADMIN_READ_KEY",
}


def _check_admin_keys_block(label: str, gw_cfg: dict[str, Any]) -> list[str]:
    """gateway_yaml `admin:` names the three scoped keys and states the legacy flag."""
    errors: list[str] = []
    admin_cfg = gw_cfg.get("admin")
    if not isinstance(admin_cfg, dict):
        return [f"{label}: gateway_yaml template missing 'admin:'"]
    if set(admin_cfg) != set(ADMIN_KEY_ENV) | {"accept_legacy_operator_key"}:
        errors.append(f"{label}: gateway_yaml admin must hold exactly "
                      f"{sorted(set(ADMIN_KEY_ENV) | {'accept_legacy_operator_key'})}")
    for field, env_name in ADMIN_KEY_ENV.items():
        if admin_cfg.get(field) != f"env:{env_name}":
            errors.append(f"{label}: gateway_yaml admin.{field} must be 'env:{env_name}'")
    if not isinstance(admin_cfg.get("accept_legacy_operator_key"), bool):
        errors.append(f"{label}: gateway_yaml admin.accept_legacy_operator_key must be an explicit boolean")
    coordinator_cfg = gw_cfg.get("coordinator")
    if not isinstance(coordinator_cfg, dict) or coordinator_cfg.get("operator_key") != "env:COORDINATOR_OPERATOR_KEY":
        errors.append(f"{label}: gateway_yaml coordinator.operator_key must be 'env:COORDINATOR_OPERATOR_KEY'")
    return errors


def _check_peer_key_init(label: str, services: dict[str, Any]) -> list[str]:
    errors: list[str] = []
    pki = services.get("peer-key-init")
    if not isinstance(pki, dict):
        return [f"{label}: peer-key-init service missing"]
    if pki.get("image") != services["gateway"].get("image"):
        errors.append(f"{label}: peer-key-init.image must match gateway.image")
    if pki.get("command") != ["-peer-key-init"] or pki.get("network_mode") != "none" or pki.get("restart") != "no":
        errors.append(f"{label}: peer-key-init must run -peer-key-init with network_mode none and restart no")
    if pki.get("depends_on") != {"netns": {"condition": "service_started", "restart": True}}:
        errors.append(f"{label}: peer-key-init must depend on netns (service_started, restart: true) so peer-key tmpfs stays populated")
    if _env(pki) != PROD_PEER_KEY_INIT_ENV or (pki.get("volumes") or []) != PROD_PEER_KEY_INIT_VOLUMES:
        errors.append(f"{label}: peer-key-init env/volumes mismatch")
    if pki.get("pids_limit") != 32:
        errors.append(f"{label}: peer-key-init pids_limit must be 32")
    if pki.get("ulimits") != {"core": {"soft": 0, "hard": 0}}:
        errors.append(f"{label}: peer-key-init ulimits must set core soft/hard 0")
    if (pki.get("tmpfs") or []) != ["/tmp:rw,noexec,nosuid,nodev,size=4m"]:
        errors.append(f"{label}: peer-key-init tmpfs must be ['/tmp:rw,noexec,nosuid,nodev,size=4m']")
    return errors


def _check_peer_key_volume(label: str, compose_doc: dict[str, Any]) -> list[str]:
    peer_vol = (compose_doc.get("volumes") or {}).get("peer-key")
    peer_opts = peer_vol.get("driver_opts") if isinstance(peer_vol, dict) else None
    opts_tokens = str((peer_opts or {}).get("o", "")).split(",")
    if not (
        isinstance(peer_vol, dict)
        and set(peer_vol) == {"driver", "driver_opts"}
        and peer_vol.get("driver") == "local"
        and isinstance(peer_opts, dict)
        and set(peer_opts) == {"type", "device", "o"}
        and peer_opts.get("type") == "tmpfs"
        and peer_opts.get("device") == "tmpfs"
        and opts_tokens == PEER_KEY_TMPFS_OPTS
    ):
        return [f"{label}: volumes.peer-key must be a tmpfs volume with exact driver_opts.o {','.join(PEER_KEY_TMPFS_OPTS)}"]
    return []


def _same_yaml_value(a: Any, b: Any) -> bool:
    if type(a) is not type(b):
        return False
    if isinstance(a, dict):
        return a.keys() == b.keys() and all(_same_yaml_value(a[k], b[k]) for k in a)
    if isinstance(a, list):
        return len(a) == len(b) and all(_same_yaml_value(x, y) for x, y in zip(a, b))
    return a == b


def _extract_gw_template_cfg(tmpl: str, label: str) -> tuple[dict[str, Any] | None, list[str]]:
    sanitized = re.sub(r"^[ \t]*@@[A-Z0-9_]+@@[ \t]*$", "", tmpl, flags=re.MULTILINE)
    sanitized = re.sub(r"@@[A-Z0-9_]+@@", "placeholder", sanitized)
    try:
        parsed = yaml.load(sanitized, Loader=_NoDupSafeLoader)
    except yaml.YAMLError as exc:
        return None, [f"{label}: gateway_yaml template invalid YAML: {exc}"]
    if not isinstance(parsed, dict):
        return None, [f"{label}: gateway_yaml template must parse to a YAML mapping"]
    return parsed, []


def standby_canonical_doc(doc: dict[str, Any]) -> dict[str, Any]:
    """The standby document with repin fields and template copies masked."""
    d = copy.deepcopy(doc)
    d.pop("x-malibu-pin-state", None)
    services = d.get("services") if isinstance(d.get("services"), dict) else {}
    for name in ("gateway", "peer-key-init"):
        if isinstance(services.get(name), dict) and "image" in services[name]:
            services[name]["image"] = PIN_TOKEN
    ci_env = (services.get("config-init") or {}).get("environment") if isinstance(services.get("config-init"), dict) else None
    if isinstance(ci_env, dict):
        for key in ("GATEWAY_YAML_TEMPLATE", "CADDYFILE_TEMPLATE"):
            if key in ci_env:
                ci_env[key] = "<template>"
    return d


def standby_canonical_sha256(doc: dict[str, Any]) -> str:
    def plain(node: Any) -> Any:
        if isinstance(node, dict):
            if not all(isinstance(k, str) for k in node):
                raise ValueError("non-string mapping key")
            return {k: plain(v) for k, v in node.items()}
        if isinstance(node, list):
            return [plain(v) for v in node]
        if node is None or isinstance(node, (str, bool, int, float)):
            return node
        raise ValueError(f"unsupported YAML value type {type(node).__name__}")

    try:
        blob = json.dumps(plain(standby_canonical_doc(doc)), sort_keys=True, separators=(",", ":"))
    except (ValueError, TypeError, RecursionError) as exc:
        return f"unhashable: {exc}"
    return hashlib.sha256(blob.encode()).hexdigest()


def check_standby(
    standby_compose: dict[str, Any] | None,
    standby_compose_text: str,
    prod_compose: dict[str, Any] | None,
    staging_compose: dict[str, Any] | None,
    standby_phala: dict[str, Any] | None,
    require_pinned: bool = False,
    staging_compose_text: str = "",
) -> list[str]:
    """Validate deploy/tee/docker-compose.standby.yaml and deploy/tee/phala.standby.toml."""
    errors: list[str] = []
    if not isinstance(standby_compose, dict):
        return ["docker-compose.standby.yaml: must parse to a YAML mapping"]
    if not isinstance(standby_phala, dict):
        return ["phala.standby.toml: must parse to a TOML table"]
    if "\r" in standby_compose_text:
        errors.append("docker-compose.standby.yaml: carriage return (\\r) is not allowed")
    errors += check_ascii("docker-compose.standby.yaml", standby_compose_text)
    errors += check_dollars(standby_compose_text)
    errors += check_compose_escapes("docker-compose.standby.yaml", standby_compose_text)
    if _typed(standby_phala) != _typed(CANONICAL_STANDBY_PHALA):
        errors.append("phala.standby.toml: differs from CANONICAL_STANDBY_PHALA (values or TOML types)")
    if standby_compose.get("name") != "malibu-tee-standby":
        errors.append("docker-compose.standby.yaml: top-level name must be 'malibu-tee-standby'")
    extra_top = set(standby_compose) - TOP_LEVEL_KEYS
    if extra_top:
        errors.append(f"docker-compose.standby.yaml: top-level keys not allowed: {sorted(extra_top)}")
    pin_state = standby_compose.get("x-malibu-pin-state")
    if pin_state not in ("pinned", "unpinned"):
        errors.append("docker-compose.standby.yaml: x-malibu-pin-state must be 'pinned' or 'unpinned'")
    if require_pinned and pin_state != "pinned":
        errors.append("docker-compose.standby.yaml: x-malibu-pin-state must be 'pinned' (--require-pinned)")
    services = standby_compose.get("services")
    if not isinstance(services, dict) or set(services) != set(STANDBY_ALLOWED_KEYS):
        errors.append(f"docker-compose.standby.yaml: services must be exactly {sorted(STANDBY_ALLOWED_KEYS)}")
        return errors
    errors += check_pinned_childgate("docker-compose.standby.yaml", standby_compose_text, services)
    if "DSTACK_DOCKER_" in standby_compose_text or any("DSTACK_DOCKER_" in x for x in _parsed_strings(standby_compose)):
        errors.append("docker-compose.standby.yaml: DSTACK_DOCKER_* must not reach any service")
    for bad_seed in FORBIDDEN_PEER_SEED_ENVS:
        pat = re.compile(rf"\b{re.escape(bad_seed)}\b")
        if pat.search(standby_compose_text) or any(pat.search(x) for x in _parsed_strings(standby_compose)):
            errors.append(f"docker-compose.standby.yaml: {bad_seed} is forbidden in TEE compose (use peer-key-init and _FILE)")
    for name, svc in services.items():
        if not isinstance(svc, dict):
            errors.append(f"docker-compose.standby.yaml: {name}: service must be a mapping")
            continue
        unknown = set(svc) - STANDBY_ALLOWED_KEYS[name]
        if unknown:
            errors.append(f"docker-compose.standby.yaml: {name}: keys not allowed: {sorted(unknown)}")
        if svc.get("read_only") is not True:
            errors.append(f"docker-compose.standby.yaml: {name}: read_only must be true")
        if svc.get("privileged"):
            errors.append(f"docker-compose.standby.yaml: {name}: privileged must not be set")
        if svc.get("cap_drop") != ["ALL"]:
            errors.append(f"docker-compose.standby.yaml: {name}: cap_drop must be ['ALL']")
        if name == "caddy":
            if svc.get("ports") != [f"{PUBLISHED_PORT}:{PUBLISHED_PORT}"]:
                errors.append(
                    f"docker-compose.standby.yaml: caddy: ports must be exactly ['{PUBLISHED_PORT}:{PUBLISHED_PORT}'] (never 443)"
                )
            if svc.get("cap_add") != ["NET_BIND_SERVICE"]:
                errors.append(
                    "docker-compose.standby.yaml: caddy: cap_add must be ['NET_BIND_SERVICE'] "
                    "(required in bounding set for official caddy binary under no-new-privileges)"
                )
        elif svc.get("ports") is not None:
            errors.append(f"docker-compose.standby.yaml: {name}: standby must not publish any ports")
        if svc.get("ipc") != "private":
            errors.append(f"docker-compose.standby.yaml: {name}: ipc must be 'private'")
        if svc.get("logging") != {"driver": "none"}:
            errors.append(f"docker-compose.standby.yaml: {name}: logging must be {{driver: none}}")
        if NNP not in (svc.get("security_opt") or []):
            errors.append(f"docker-compose.standby.yaml: {name}: security_opt must include {NNP}")
        for key, value in _env(svc).items():
            if "${" not in value:
                continue
            if name == "gateway" and key in GATEWAY_OPTIONAL_ENV:
                ref = OPTIONAL_REF_RE.match(value)
                if not ref or ref.group("name") != key:
                    errors.append(f"docker-compose.standby.yaml: {name}: environment {key} may only reference ${{{key}:-}}")
                continue
            ref = REQUIRED_REF_RE.match(value)
            if not ref or ref.group("name") != key:
                errors.append(f"docker-compose.standby.yaml: {name}: environment {key} may only reference ${{{key}:?required}}")

    got_hash = standby_canonical_sha256(standby_compose)
    if got_hash != STANDBY_CANONICAL_SHA256:
        errors.append(
            f"docker-compose.standby.yaml: canonical sha256 {got_hash}, STANDBY_CANONICAL_SHA256 is "
            f"{STANDBY_CANONICAL_SHA256}. Update with --print-expected standby-hash"
        )
    # Validate single # image-source-commit and # image-inputs-id lines match staging.
    st_sources = re.findall(r"^    # image-source-commit: (\S+)$", standby_compose_text, re.M)
    st_inputs = re.findall(r"^    # image-inputs-id: (\S+)$", standby_compose_text, re.M)
    pinned = pin_state == "pinned" or require_pinned
    if len(st_sources) != 1 or (pinned and not COMMIT_RE.match(st_sources[0])) or (not pinned and st_sources[0] != "<pin>"):
        errors.append(f"docker-compose.standby.yaml: must have exactly one valid # image-source-commit line, got {st_sources}")
    if len(st_inputs) != 1 or (pinned and not HEX64_RE.match(st_inputs[0])) or (not pinned and st_inputs[0] != "<pin>"):
        errors.append(f"docker-compose.standby.yaml: must have exactly one valid # image-inputs-id line, got {st_inputs}")
    if staging_compose_text:
        sg_sources = sorted(set(re.findall(r"^    # image-source-commit: (\S+)$", staging_compose_text, re.M)))
        sg_inputs = sorted(set(re.findall(r"^    # image-inputs-id: (\S+)$", staging_compose_text, re.M)))
        if len(st_sources) == 1 and sg_sources and st_sources != sg_sources:
            errors.append(
                f"docker-compose.standby.yaml: # image-source-commit {st_sources} must match "
                f"docker-compose.staging.yaml {sg_sources}"
            )
        if len(st_inputs) == 1 and sg_inputs and st_inputs != sg_inputs:
            errors.append(
                f"docker-compose.standby.yaml: # image-inputs-id {st_inputs} must match "
                f"docker-compose.staging.yaml {sg_inputs}"
            )
    if isinstance(staging_compose, dict) and isinstance(staging_compose.get("services"), dict):
        st_svcs = staging_compose["services"]
        for svc_name in ("gateway", "caddy", "netns", "config-init"):
            if services[svc_name].get("image") != (st_svcs.get(svc_name) or {}).get("image"):
                errors.append(f"docker-compose.standby.yaml: {svc_name}.image must match docker-compose.staging.yaml")
    # Ensure config-init template env vars match x-malibu-templates anchors exactly.
    templates = standby_compose.get("x-malibu-templates") or {}
    if set(templates) != {"gateway_yaml", "caddyfile"}:
        errors.append("docker-compose.standby.yaml: x-malibu-templates must hold exactly gateway_yaml and caddyfile")
    ci_env = _env(services["config-init"])
    if ci_env.get("GATEWAY_YAML_TEMPLATE") != templates.get("gateway_yaml") or ci_env.get("CADDYFILE_TEMPLATE") != templates.get("caddyfile"):
        errors.append("docker-compose.standby.yaml: config-init templates must equal x-malibu-templates anchors")
    st_ci_cmd_raw = services["config-init"].get("command")
    st_ci_cmd = " ".join(str(x) for x in st_ci_cmd_raw) if isinstance(st_ci_cmd_raw, list) else str(st_ci_cmd_raw or "")
    if PASS_FRAGMENT_REFUSAL_GUARD not in st_ci_cmd:
        errors.append(
            "docker-compose.standby.yaml: config-init must refuse pass_replica_count/pass_abuse_scoring "
            "in the models fragment"
        )
    errors += _check_peer_key_init("docker-compose.standby.yaml", services)
    if (services["netns"].get("volumes") or []) != ["peer-key:/run/malibu-peer:ro"]:
        errors.append("docker-compose.standby.yaml: netns must mount peer-key:/run/malibu-peer:ro to keep tmpfs alive after peer-key-init exits")
    if services["netns"].get("restart") != "unless-stopped":
        errors.append("docker-compose.standby.yaml: netns must set restart: unless-stopped")
    want_networks = {EDGE: {"driver": "bridge", "ipam": {"config": [{"subnet": STANDBY_SUBNET}]}}}
    if standby_compose.get("networks") != want_networks:
        errors.append(f"docker-compose.standby.yaml: networks must be exactly {want_networks} (distinct from prod)")
    if services["netns"].get("networks") != {EDGE: {"ipv4_address": STANDBY_NETNS_IP}}:
        errors.append(f"docker-compose.standby.yaml: netns.networks must be {{{EDGE}: {{ipv4_address: {STANDBY_NETNS_IP}}}}}")
    if services["caddy"].get("networks") != {EDGE: {"ipv4_address": STANDBY_CADDY_IP}}:
        errors.append(f"docker-compose.standby.yaml: caddy.networks must be {{{EDGE}: {{ipv4_address: {STANDBY_CADDY_IP}}}}}")
    errors += _check_peer_key_volume("docker-compose.standby.yaml", standby_compose)
    st_vols = standby_compose.get("volumes") or {}
    if not isinstance(st_vols, dict) or set(st_vols) != {"standby-config", "caddy-data", "gateway-data", "peer-key"}:
        errors.append("docker-compose.standby.yaml: top-level volumes must be exactly ['caddy-data', 'gateway-data', 'peer-key', 'standby-config']")
    else:
        if st_vols.get("standby-config") is not None:
            errors.append("docker-compose.standby.yaml: standby-config must have no driver/name overrides")
        if st_vols.get("gateway-data") != SHARED_GATEWAY_DATA_VOLUME:
            errors.append(f"docker-compose.standby.yaml: volumes.gateway-data must be exactly {SHARED_GATEWAY_DATA_VOLUME}")
        if st_vols.get("caddy-data") != SHARED_CADDY_DATA_VOLUME:
            errors.append(f"docker-compose.standby.yaml: volumes.caddy-data must be exactly {SHARED_CADDY_DATA_VOLUME}")
    gw_env = _env(services["gateway"])
    if gw_env.get("MACPROVIDER_GATEWAY_REPLICATION_ROLE") != "standby":
        errors.append("docker-compose.standby.yaml: gateway must set MACPROVIDER_GATEWAY_REPLICATION_ROLE='standby'")
    if gw_env.get("MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE") != "/run/malibu-peer/seed":
        errors.append("docker-compose.standby.yaml: gateway must read peer seed from /run/malibu-peer/seed")
    if gw_env.get("MACPROVIDER_GATEWAY_STANDBY_LISTEN") != f"{STANDBY_NETNS_IP}:{GATEWAY_PORT}":
        errors.append(f"docker-compose.standby.yaml: gateway must set MACPROVIDER_GATEWAY_STANDBY_LISTEN={STANDBY_NETNS_IP}:{GATEWAY_PORT}")
    if gw_env.get("MACPROVIDER_GATEWAY_CADDY_DATA_DIR") != "/var/lib/malibu-caddy-data":
        errors.append("docker-compose.standby.yaml: gateway must set MACPROVIDER_GATEWAY_CADDY_DATA_DIR=/var/lib/malibu-caddy-data")
    if services["gateway"].get("depends_on") != {
        "config-init": {"condition": "service_completed_successfully", "restart": True},
        "peer-key-init": {"condition": "service_completed_successfully", "restart": True},
        "netns": {"condition": "service_started", "restart": True},
    }:
        errors.append("docker-compose.standby.yaml: gateway must depend on config-init, peer-key-init, and netns with restart: true (no db-import)")
    if services["caddy"].get("command") != STANDBY_CADDY_COMMAND:
        errors.append("docker-compose.standby.yaml: caddy must wait on standby /healthz before starting")
    if services["caddy"].get("user") != "65532:65532":
        errors.append("docker-compose.standby.yaml: caddy must run as user '65532:65532' (matching nonroot gateway caddy-data ownership)")
    if _env(services["caddy"]).get("XDG_DATA_HOME") != "/tmp/caddy-data":
        errors.append("docker-compose.standby.yaml: caddy must set XDG_DATA_HOME=/tmp/caddy-data")
    if any("caddy-data" in str(v) for v in (services["caddy"].get("volumes") or [])):
        errors.append("docker-compose.standby.yaml: caddy must not mount caddy-data")
    if "caddy-data:/var/lib/malibu-caddy-data" not in (services["gateway"].get("volumes") or []):
        errors.append("docker-compose.standby.yaml: gateway must mount caddy-data:/var/lib/malibu-caddy-data rw for C1 certs")
    if "peer-key:/run/malibu-peer:ro" not in (services["gateway"].get("volumes") or []):
        errors.append("docker-compose.standby.yaml: gateway must mount peer-key:/run/malibu-peer:ro")
    for svc_name, svc in services.items():
        svols = svc.get("volumes") or []
        if any("caddy-mtls" in str(v) for v in svols):
            errors.append(f"docker-compose.standby.yaml: {svc_name} must not mount caddy-mtls")
        if svc_name != "peer-key-init" and any("dstack.sock" in str(v) for v in svols):
            errors.append(f"docker-compose.standby.yaml: {svc_name} must not mount dstack.sock")
        if svc_name not in ("netns", "peer-key-init", "gateway") and any("peer-key" in str(v) for v in svols):
            errors.append(f"docker-compose.standby.yaml: {svc_name} must not mount peer-key")
        if svc_name != "gateway" and any("gateway-data" in str(v) for v in svols):
            errors.append(f"docker-compose.standby.yaml: {svc_name} must not mount gateway-data")
        if svc_name != "peer-key-init" and any(isinstance(v, dict) and str(v.get("source", "")).rstrip("/") in ("/var/run", "/run", "/") for v in svols):
            errors.append(f"docker-compose.standby.yaml: {svc_name} must not bind-mount a parent directory of dstack.sock")
    st_cf = (standby_compose.get("x-malibu-templates") or {}).get("caddyfile") or ""
    st_cf_lines = [ln for ln in st_cf.splitlines() if not ln.lstrip().startswith("#")]
    st_cf_nc = "\n".join(st_cf_lines)
    for req_cf in (
        "admin off",
        "persist_config off",
        "auto_https off",
        f"grace_period {CADDY_GRACE_PERIOD}",
        f"servers :{PUBLISHED_PORT}",
        "fallback_policy require",
        "output discard",
        "/admin/replication/status",
        "/admin/replication/promote",
        f"reverse_proxy {STANDBY_NETNS_IP}:{GATEWAY_PORT}",
        'respond "standby" 503',
    ):
        if req_cf not in st_cf_nc:
            errors.append(f"docker-compose.standby.yaml: caddyfile missing {req_cf!r}")
    rp_count = len(re.findall(r"(?:^|\{)\s*reverse_proxy\b", st_cf_nc, re.M))
    if rp_count != 2:
        errors.append(f"docker-compose.standby.yaml: caddyfile must contain exactly 2 reverse_proxy directives, found {rp_count}")
    for forbidden_cf in (
        "https_port",
        "issuer acme",
        "trusted_proxies",
        "path_regexp",
        "https://",
        "/readyz",
        "/metrics",
        "/admin/replication/demote-reset",
        "/admin/replication/fence",
        "/admin/replication/unfence",
    ):
        if forbidden_cf in st_cf_nc:
            errors.append(f"docker-compose.standby.yaml: caddyfile must not contain {forbidden_cf!r}")
    if re.search(r"(?<![0-9])0*443(?![0-9])", st_cf_nc):
        errors.append("docker-compose.standby.yaml: caddyfile must not contain port 443")
    if re.search(r"(?:^|\{)\s*tls\b", st_cf_nc, re.M):
        errors.append("docker-compose.standby.yaml: caddyfile must not contain a tls directive")
    if re.search(r"(?:^|\{)\s*path\s+[^}\n]*\*", st_cf_nc, re.M):
        errors.append("docker-compose.standby.yaml: caddyfile must not use wildcard path globs")
    gateway_only_env_names = (
        "GOOGLE_OAUTH_CLIENT_ID",
        "GOOGLE_OAUTH_CLIENT_SECRET",
        "MALIBU_SUPPORT_WEBHOOK_URL",
        "MALIBU_SUPPORT_WEBHOOK_SECRET",
        "MALIBU_SUPPORT_AGENT_TOKEN",
        "MALIBU_SUPPORT_APPROVER_TOKEN",
        "MALIBU_SUPPORT_GRANT_TOKEN",
        *ADMIN_KEY_ENV.values(),
    )
    for env_name in gateway_only_env_names:
        want_ref = f"${{{env_name}:?required}}"
        if gw_env.get(env_name) != want_ref:
            errors.append(f"docker-compose.standby.yaml: gateway: {env_name} must be {want_ref!r}")
    for other_name, other_svc in services.items():
        if other_name == "gateway":
            continue
        other_env = _env(other_svc)
        for env_name in gateway_only_env_names:
            if env_name in other_env:
                errors.append(f"docker-compose.standby.yaml: {other_name}: must not receive {env_name}")
    st_tmpl = (standby_compose.get("x-malibu-templates") or {}).get("gateway_yaml") or ""
    st_cfg, s_errs = _extract_gw_template_cfg(st_tmpl, "docker-compose.standby.yaml")
    errors += s_errs
    if isinstance(st_cfg, dict):
        errors += _check_disabled_seller_marketplace("docker-compose.standby.yaml", st_cfg, st_tmpl)
    errors += _check_seller_env_absent(
        "docker-compose.standby.yaml",
        services,
        st_cfg,
        gw_tmpl=st_tmpl,
        extra_templates={k: v for k, v in templates.items() if k != "gateway_yaml" and isinstance(v, str)},
    )
    errors += _check_retire_databases_env("docker-compose.standby.yaml", services, require_seller=True)
    errors += _check_remove_retired_env("docker-compose.standby.yaml", services)
    # Seller-config, storage, and shared volume parity with prod.
    if isinstance(prod_compose, dict):
        prod_svcs = prod_compose.get("services") if isinstance(prod_compose.get("services"), dict) else {}
        prod_gw_env = _env(prod_svcs.get("gateway") or {}) if isinstance(prod_svcs.get("gateway"), dict) else {}
        prod_retire_raw = prod_gw_env.get(RETIRE_DATABASES_ENV_NAME)
        st_retire_raw = gw_env.get(RETIRE_DATABASES_ENV_NAME)
        if prod_retire_raw is not None and st_retire_raw is not None:
            p_names, p_r_errs = _parse_retire_env_value(prod_retire_raw)
            s_names, s_r_errs = _parse_retire_env_value(st_retire_raw)
            if not p_r_errs and not s_r_errs and set(p_names) != set(s_names):
                errors.append(
                    f"docker-compose.standby.yaml: gateway: {RETIRE_DATABASES_ENV_NAME} {sorted(s_names)} "
                    f"must match docker-compose.prod.yaml {sorted(p_names)}"
                )
        elif prod_retire_raw != st_retire_raw:
            errors.append(
                f"docker-compose.standby.yaml: gateway: {RETIRE_DATABASES_ENV_NAME} must match docker-compose.prod.yaml"
            )
        if (REMOVE_RETIRED_ENV_NAME in prod_gw_env) != (REMOVE_RETIRED_ENV_NAME in gw_env):
            errors.append(
                f"docker-compose.standby.yaml: gateway: {REMOVE_RETIRED_ENV_NAME} must match docker-compose.prod.yaml"
            )
        prod_vols = prod_compose.get("volumes") or {}
        if isinstance(st_vols, dict) and isinstance(prod_vols, dict):
            for shared_vol in ("gateway-data", "caddy-data"):
                if st_vols.get(shared_vol) != prod_vols.get(shared_vol):
                    errors.append(f"docker-compose.standby.yaml: volumes.{shared_vol} must match docker-compose.prod.yaml")
        prod_tmpl = (prod_compose.get("x-malibu-templates") or {}).get("gateway_yaml") or ""
        prod_cfg, p_errs = _extract_gw_template_cfg(prod_tmpl, "docker-compose.prod.yaml")
        errors += p_errs
        if prod_cfg and st_cfg:
            if st_cfg.get("listen") != {"bind_address": STANDBY_NETNS_IP, "port": GATEWAY_PORT}:
                errors.append(f"docker-compose.standby.yaml: gateway_yaml.listen must be {{bind_address: {STANDBY_NETNS_IP}, port: {GATEWAY_PORT}}}")
            if st_cfg.get("proxy") != {"trusted_cidrs": [f"{STANDBY_CADDY_IP}/32"]}:
                errors.append(f"docker-compose.standby.yaml: gateway_yaml.proxy.trusted_cidrs must be [{STANDBY_CADDY_IP}/32]")
            if prod_cfg.get("storage") != st_cfg.get("storage"):
                errors.append("docker-compose.standby.yaml: gateway_yaml.storage must match docker-compose.prod.yaml")
            if prod_cfg.get("cors") != st_cfg.get("cors"):
                errors.append("docker-compose.standby.yaml: gateway_yaml.cors must match docker-compose.prod.yaml")
            if prod_cfg.get("seller_marketplace") != st_cfg.get("seller_marketplace"):
                errors.append("docker-compose.standby.yaml: gateway_yaml.seller_marketplace must match docker-compose.prod.yaml")
            if prod_cfg.get("admin") != st_cfg.get("admin"):
                errors.append("docker-compose.standby.yaml: gateway_yaml.admin must match docker-compose.prod.yaml")
            prod_rb = prod_cfg.get("router_backend") if isinstance(prod_cfg.get("router_backend"), dict) else {}
            st_rb = st_cfg.get("router_backend") if isinstance(st_cfg.get("router_backend"), dict) else {}
            for pass_key in PASS_FRAGMENT_KEYS:
                if pass_key not in prod_rb or pass_key not in st_rb:
                    errors.append(
                        f"docker-compose.standby.yaml: gateway_yaml.router_backend.{pass_key} must be set in both "
                        "docker-compose.prod.yaml and docker-compose.standby.yaml"
                    )
                elif not _same_yaml_value(prod_rb[pass_key], st_rb[pass_key]):
                    errors.append(
                        f"docker-compose.standby.yaml: gateway_yaml.router_backend.{pass_key} must match "
                        "docker-compose.prod.yaml"
                    )
        if st_cfg:
            errors += _check_admin_keys_block("docker-compose.standby.yaml", st_cfg)
            if _dig(st_cfg, ("support", "grant_token")) != "env:MALIBU_SUPPORT_GRANT_TOKEN":
                errors.append("docker-compose.standby.yaml: gateway_yaml support.grant_token must be 'env:MALIBU_SUPPORT_GRANT_TOKEN'")
        if st_cfg:
            cors_cfg = st_cfg.get("cors") if isinstance(st_cfg.get("cors"), dict) else {}
            allowed_origins = set(cors_cfg.get("allowed_origins") or []) if isinstance(cors_cfg.get("allowed_origins"), list) else set()
            auth_cfg = st_cfg.get("auth") if isinstance(st_cfg.get("auth"), dict) else {}
            oauth_cfg = auth_cfg.get("oauth") if isinstance(auth_cfg.get("oauth"), dict) else {}
            return_to_list = oauth_cfg.get("return_to_allowlist") or []
            if isinstance(return_to_list, list):
                for entry in return_to_list:
                    if not isinstance(entry, str):
                        continue
                    parts = urlsplit(entry)
                    scheme = parts.scheme.lower()
                    if scheme not in ("http", "https"):
                        # Native app custom callback schemes do not send CORS requests,
                        # but must still forbid dangerous schemes, userinfo, query, fragment, backslash, and dot segments.
                        if scheme in ("javascript", "data", "file", "vbscript", "blob", "about") or not parts.netloc:
                            errors.append(
                                f"docker-compose.standby.yaml: gateway_yaml.auth.oauth.return_to_allowlist invalid custom scheme entry {entry!r}"
                            )
                        elif "@" in parts.netloc or parts.query or parts.fragment or "?" in entry or "#" in entry or "\\" in entry:
                            errors.append(
                                f"docker-compose.standby.yaml: gateway_yaml.auth.oauth.return_to_allowlist custom scheme entry {entry!r} has forbidden components"
                            )
                        elif any(seg.lower() in (".", "..", "%2e", "%2e%2e") for seg in parts.path.split("/")):
                            errors.append(
                                f"docker-compose.standby.yaml: gateway_yaml.auth.oauth.return_to_allowlist custom scheme entry {entry!r} has dot segment"
                            )
                        continue
                    origin = f"{parts.scheme}://{parts.netloc}" if parts.scheme and parts.netloc else entry
                    if origin not in allowed_origins:
                        errors.append(
                            f"docker-compose.standby.yaml: gateway_yaml.auth.oauth.return_to_allowlist origin {origin!r} missing from cors.allowed_origins"
                        )
    return errors


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--compose", type=Path, default=DEFAULT_COMPOSE)
    parser.add_argument("--phala", type=Path, default=DEFAULT_PHALA)
    parser.add_argument("--prod-compose", type=Path, default=DEFAULT_PROD_COMPOSE)
    parser.add_argument("--prod-phala", type=Path, default=DEFAULT_PROD_PHALA)
    parser.add_argument("--standby-compose", type=Path, default=DEFAULT_STANDBY_COMPOSE)
    parser.add_argument("--standby-phala", type=Path, default=DEFAULT_STANDBY_PHALA)
    parser.add_argument("--pre-launch", type=Path, default=DEFAULT_PRELAUNCH)
    parser.add_argument("--overlay", type=Path, default=DEFAULT_OVERLAY)
    parser.add_argument("--profile", type=Path, default=DEFAULT_PROFILE)
    parser.add_argument("--readme", type=Path, default=DEFAULT_README)
    parser.add_argument(
        "--require-pinned",
        action="store_true",
        help="fail unless x-malibu-pin-state is pinned (pre-deploy gate)",
    )
    parser.add_argument(
        "--print-expected",
        choices=("pre-launch", "pre-launch-registry-login", "hash", "canonical-compose", "prod-hash", "standby-hash",
                 "prod-config-init-hash"),
        help="print the regenerated pre-launch.sh (redirect it into deploy/tee/pre-launch.sh), its "
        "registry-login variant (attested-upstream prod only), the profile hash lines to paste after a "
        "seccomp profile change, or PROD_CANONICAL_SHA256 for the current prod file, then exit",
    )
    args = parser.parse_args(argv)
    if args.print_expected == "canonical-compose":
        # Paste between the r''' quotes of CANONICAL_COMPOSE after a compose-only change.
        sys.stdout.write(canonical_compose_text(read_regular(args.compose).decode(), read_regular(args.profile)))
        return 0
    if args.print_expected == "prod-hash":
        prod_doc = yaml.load(read_regular(args.prod_compose).decode(), Loader=_NoDupSafeLoader)
        print(prod_canonical_sha256(prod_doc, prod_is_attested(prod_doc.get("services"))))
        return 0
    if args.print_expected == "prod-config-init-hash":
        prod_doc = yaml.load(read_regular(args.prod_compose).decode(), Loader=_NoDupSafeLoader)
        print(prod_config_init_sha256(prod_doc.get("services")))
        return 0
    if args.print_expected == "standby-hash":
        standby_doc = yaml.load(read_regular(args.standby_compose).decode(), Loader=_NoDupSafeLoader)
        print(standby_canonical_sha256(standby_doc))
        return 0
    if args.print_expected == "pre-launch-registry-login":
        # Only for a cutover PR that puts docker-compose.prod.yaml in attested mode.
        sys.stdout.write(with_registry_login(expected_prelaunch(read_regular(args.profile))))
        return 0
    if args.print_expected:
        sys.stdout.write(expected_outputs(read_regular(args.profile))[args.print_expected])
        return 0
    compose_text, errors = read_strict(args.compose)
    errors += check_compose_escapes("docker-compose.staging.yaml", compose_text)
    prelaunch_text, more = read_strict(args.pre_launch)
    phala_text, phala_errors = read_strict(args.phala)
    errors += more + phala_errors
    staging_doc = yaml.safe_load(compose_text)
    profile_bytes = read_regular(args.profile)
    prod_attested = False
    if args.prod_compose.exists():
        prod_doc = yaml.safe_load(read_regular(args.prod_compose).decode("utf-8", "replace"))
        prod_attested = isinstance(prod_doc, dict) and prod_is_attested(prod_doc.get("services"))
    errors += check(
        staging_doc,
        compose_text,
        yaml.safe_load(read_regular(args.overlay).decode()),
        tomllib.loads(phala_text),
        prelaunch_text,
        profile_bytes,
        require_pinned=args.require_pinned,
        readme=read_regular(args.readme).decode(),
        allow_registry_login=prod_attested,
    )
    if not args.prod_compose.exists() or not args.prod_phala.exists():
        errors.append(f"missing prod deployment file(s): {args.prod_compose} / {args.prod_phala}")
        prod_doc_loaded = None
    else:
        prod_compose_text, prod_err = read_strict(args.prod_compose)
        prod_phala_text, prod_phala_err = read_strict(args.prod_phala)
        errors += prod_err + prod_phala_err
        prod_doc_loaded = yaml.safe_load(prod_compose_text)
        errors += check_prod(
            prod_doc_loaded,
            prod_compose_text,
            staging_doc,
            tomllib.loads(prod_phala_text),
            profile_bytes,
            require_pinned=args.require_pinned,
            staging_compose_text=compose_text,
        )
    if not args.standby_compose.exists() or not args.standby_phala.exists():
        errors.append(f"missing standby deployment file(s): {args.standby_compose} / {args.standby_phala}")
    else:
        standby_compose_text, standby_err = read_strict(args.standby_compose)
        standby_phala_text, standby_phala_err = read_strict(args.standby_phala)
        errors += standby_err + standby_phala_err
        errors += check_standby(
            yaml.safe_load(standby_compose_text),
            standby_compose_text,
            prod_doc_loaded,
            staging_doc,
            tomllib.loads(standby_phala_text),
            require_pinned=args.require_pinned,
            staging_compose_text=compose_text,
        )
    if args.readme == DEFAULT_README:
        dockerfiles = [read_regular(TEE_DIR / f"Dockerfile.{n}").decode() for n in ("gateway", "tee-router")]
        buildkit = read_regular(TEE_DIR / "buildkit-image.txt").decode()
        errors += check_pinned_inputs(read_regular(args.readme).decode(), dockerfiles, buildkit)
    for err in errors:
        print(f"check_tee_compose: {err}", file=sys.stderr)
    if errors:
        return 1
    state = staging_doc.get("x-malibu-pin-state")
    print(f"check_tee_compose: OK (pin state: {state})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
