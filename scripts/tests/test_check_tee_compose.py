"""Failing-mutation tests for scripts/check_tee_compose.py.

Every rule of the checker has at least one mutation here that must make it
fail with that rule's message. Each mutation is asserted to actually change
the input, so a mutation that silently no-ops cannot pass.
"""

from __future__ import annotations

import subprocess
import os
import base64
import copy
import hashlib
import io
import json
import re
import sys
import tomllib
import contextlib
import unittest
from contextlib import redirect_stderr, redirect_stdout
from dataclasses import dataclass, field
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import Any, Callable

import yaml

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import check_tee_compose as ctc  # noqa: E402

REPO_COMPOSE_TEXT = ctc.DEFAULT_COMPOSE.read_text()


def unpinned(text: str) -> str:
    """The compose text with every pin field reset to <pin> (pin state unpinned).

    The mutation cases are written against the unpinned layout, so they keep
    working once the repo file is pinned; the repo file itself is checked as-is
    in test_repo_compose_passes_as_committed.
    """
    text = text.replace("x-malibu-pin-state: pinned\n", "x-malibu-pin-state: unpinned\n", 1)
    for pattern, _count in ctc.PIN_PATTERNS[1:]:
        text = pattern.sub(lambda m: m.group(1) + "<pin>", text)
    return text


COMPOSE_TEXT = unpinned(REPO_COMPOSE_TEXT)
BASE = {
    "compose": yaml.safe_load(COMPOSE_TEXT),
    "compose_text": COMPOSE_TEXT,
    "overlay": yaml.safe_load(ctc.DEFAULT_OVERLAY.read_text()),
    "phala": tomllib.loads(ctc.DEFAULT_PHALA.read_text()),
    "prelaunch": ctc.without_registry_login(ctc.DEFAULT_PRELAUNCH.read_text()),  # the plain form
    "profile": ctc.DEFAULT_PROFILE.read_bytes(),
    "readme": ctc.DEFAULT_README.read_text(),
}
DIGEST = "sha256:" + "a" * 64
GW_SED = '        mv -f "$$out/.Caddyfile.tmp" "$$out/Caddyfile"\n'
INPUTS_ID = "b" * 64
SOURCE_COMMIT = "e" * 40


@dataclass
class Case:
    name: str
    mutate: Callable[[dict[str, Any]], None]
    expect: str
    require_pinned: bool = False
    extra: dict[str, Any] = field(default_factory=dict)


def run(inputs: dict[str, Any], require_pinned: bool = False) -> list[str]:
    return ctc.check(require_pinned=require_pinned, **inputs)


def svc(name: str) -> Callable[[dict[str, Any]], dict[str, Any]]:
    return lambda d: d["compose"]["services"][name]


def setkey(name: str, key: str, value: Any) -> Callable[[dict[str, Any]], None]:
    return lambda d: d["compose"]["services"][name].__setitem__(key, value)


def delkey(name: str, key: str) -> Callable[[dict[str, Any]], None]:
    return lambda d: d["compose"]["services"][name].pop(key)


def setenv(name: str, key: str, value: str) -> Callable[[dict[str, Any]], None]:
    return lambda d: d["compose"]["services"][name]["environment"].__setitem__(key, value)


def tmpl(key: str, old: str, new: str) -> Callable[[dict[str, Any]], None]:
    """Edit a measured template and the config-init env copy of it."""

    env_key = {"gateway_yaml": "GATEWAY_YAML_TEMPLATE", "caddyfile": "CADDYFILE_TEMPLATE"}[key]

    def mutate(d: dict[str, Any]) -> None:
        text = d["compose"]["x-malibu-templates"][key]
        assert old in text, f"mutation target {old!r} not in {key}"
        text = text.replace(old, new, 1)
        d["compose"]["x-malibu-templates"][key] = text
        d["compose"]["services"]["config-init"]["environment"][env_key] = text

    return mutate


def script(old: str, new: str) -> Callable[[dict[str, Any]], None]:
    def mutate(d: dict[str, Any]) -> None:
        cmd = d["compose"]["services"]["config-init"]["command"]
        assert old in cmd[0], f"mutation target {old!r} not in config-init script"
        cmd[0] = cmd[0].replace(old, new, 1)

    return mutate


def text(key: str, old: str, new: str) -> Callable[[dict[str, Any]], None]:
    def mutate(d: dict[str, Any]) -> None:
        assert old in d[key], f"mutation target {old!r} not in {key}"
        d[key] = d[key].replace(old, new, 1)

    return mutate


CANON = ctc.CANONICAL_COMPOSE


def ftext(old: str, new: str, count: int = 1) -> Callable[[dict[str, Any]], None]:
    """Edit the compose FILE only (canonical unchanged); re-parse it."""

    def mutate(d: dict[str, Any]) -> None:
        assert d["compose_text"].count(old) >= count, f"mutation target {old!r} not in compose"
        d["compose_text"] = d["compose_text"].replace(old, new, count)
        d["compose"] = yaml.safe_load(d["compose_text"])

    return mutate


def both(old: str, new: str) -> Callable[[dict[str, Any]], None]:
    """Edit the compose file AND the checker's canonical text together, so
    only the invariant layer can catch the change."""

    def mutate(d: dict[str, Any]) -> None:
        ftext(old, new)(d)
        canon = d.get("canonical_compose", CANON)
        assert old in canon, f"mutation target {old!r} not in canonical"
        d["canonical_compose"] = canon.replace(old, new, 1)

    return mutate


def pre(old: str, new: str) -> Callable[[dict[str, Any]], None]:
    return text("prelaunch", old, new)


def both_pre(old: str, new: str) -> Callable[[dict[str, Any]], None]:
    """Edit pre-launch.sh AND the checker's canonical copy together."""

    def mutate(d: dict[str, Any]) -> None:
        canon = d.get("canonical_prelaunch", ctc.CANONICAL_PRELAUNCH)
        assert old in d["prelaunch"] and old in canon, f"mutation target {old!r} missing"
        d["prelaunch"] = d["prelaunch"].replace(old, new, 1)
        d["canonical_prelaunch"] = canon.replace(old, new, 1)

    return mutate


def unpinned_hex(field: str) -> Callable[[dict[str, Any]], None]:
    """Fill one pin field with hex while the state stays unpinned."""

    def mutate(d: dict[str, Any]) -> None:
        if field == "inputs":
            ftext("# image-inputs-id: <pin>", "# image-inputs-id: " + INPUTS_ID)(d)
        elif field == "source":
            ftext("# image-source-commit: <pin>", "# image-source-commit: " + SOURCE_COMMIT)(d)
        elif field == "proof":
            ftext("TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: <pin>", "TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: " + "c" * 64)(d)
        else:
            ftext(f"malibu-core-{field}@sha256:<pin>", f"malibu-core-{field}@{DIGEST}")(d)

    return mutate


def pinned_split_ids(d: dict[str, Any]) -> None:
    fully_pinned(d)
    d["compose_text"] = d["compose_text"].replace("# image-inputs-id: " + INPUTS_ID, "# image-inputs-id: " + "d" * 64, 1)


def pinned_split_sources(d: dict[str, Any]) -> None:
    fully_pinned(d)
    d["compose_text"] = d["compose_text"].replace("# image-source-commit: " + SOURCE_COMMIT, "# image-source-commit: " + "f" * 40, 1)


def readme(old: str, new: str) -> Callable[[dict[str, Any]], None]:
    return text("readme", old, new)


def pinned_images(d: dict[str, Any]) -> None:
    d["compose"]["x-malibu-pin-state"] = "pinned"


def fully_pinned(d: dict[str, Any]) -> None:
    pinned_images(d)
    for name in ("gateway", "tee-router"):
        old = d["compose"]["services"][name]["image"]
        new = old.replace("sha256:<pin>", DIGEST)
        d["compose"]["services"][name]["image"] = new
        d["compose_text"] = d["compose_text"].replace(old, new)
    # db-import runs the gateway image through the YAML alias.
    d["compose"]["services"]["db-import"]["image"] = d["compose"]["services"]["gateway"]["image"]
    d["compose_text"] = d["compose_text"].replace("# image-inputs-id: <pin>", f"# image-inputs-id: {INPUTS_ID}")
    d["compose_text"] = d["compose_text"].replace("# image-source-commit: <pin>", f"# image-source-commit: {SOURCE_COMMIT}")
    d["compose"]["services"]["tee-router"]["environment"]["TEE_ROUTER_BINARY_ZDR_PROOF_SHA256"] = "c" * 64


def many(*fns: Callable[[dict[str, Any]], None]) -> Callable[[dict[str, Any]], None]:
    def mutate(d: dict[str, Any]) -> None:
        for fn in fns:
            fn(d)

    return mutate


DEBUG_SERVICE = {"image": "alpine@" + DIGEST, "logging": {"driver": "none"}}
GW_ENV_END = "      TEE_ROUTER_INBOUND_TOKEN: ${TEE_ROUTER_INBOUND_TOKEN:?required}\n    volumes:\n"
IMPORT_SHA_LINE = "      DB_IMPORT_SHA256: ${DB_IMPORT_SHA256:-}\n"

CASES = [
    # top level and pin state
    Case("top-level configs", lambda d: d["compose"].__setitem__("configs", {"x": {"content": "y"}}), "top-level keys not allowed"),
    Case("bad pin state", lambda d: d["compose"].__setitem__("x-malibu-pin-state", "maybe"), "x-malibu-pin-state must be"),
    Case("require pinned while unpinned", lambda d: None, "must be `pinned` (--require-pinned)", require_pinned=True),
    Case("pinned state with <pin> image", pinned_images, "gateway image digest must be 64 hex while pinned"),
    Case("pinned state with <pin> proof", pinned_images, "TEE_ROUTER_BINARY_ZDR_PROOF_SHA256 must be 64 hex while pinned"),
    Case("pinned state with <pin> inputs id", pinned_images, "image-inputs-id must be 64 hex while pinned"),
    Case("extra debug service", lambda d: d["compose"]["services"].__setitem__("debug", DEBUG_SERVICE), "services must be exactly"),
    Case("missing service", lambda d: d["compose"]["services"].pop("netns"), "services must be exactly"),
    # allowlisted keys
    Case("tee-router command flags", setkey("tee-router", "command", ["--allow-insecure-upstream"]), "tee-router: keys not allowed"),
    Case("tee-router privileged", setkey("tee-router", "privileged", True), "tee-router: keys not allowed"),
    Case("tee-router pid host", setkey("tee-router", "pid", "host"), "tee-router: keys not allowed"),
    Case("tee-router devices", setkey("tee-router", "devices", ["/dev/mem"]), "tee-router: keys not allowed"),
    Case("tee-router volumes_from", setkey("tee-router", "volumes_from", ["gateway"]), "tee-router: keys not allowed"),
    Case("tee-router user root", setkey("tee-router", "user", "0:0"), "tee-router: keys not allowed"),
    Case("tee-router env_file", setkey("tee-router", "env_file", [".env"]), "tee-router: keys not allowed"),
    Case("gateway entrypoint", setkey("gateway", "entrypoint", ["/bin/sh"]), "gateway: keys not allowed"),
    Case("gateway userns_mode", setkey("gateway", "userns_mode", "host"), "gateway: keys not allowed"),
    Case("gateway secrets", setkey("gateway", "secrets", ["x"]), "gateway: keys not allowed"),
    Case("config-init privileged", setkey("config-init", "privileged", True), "config-init: keys not allowed"),
    # images
    Case("templated image", setkey("caddy", "image", "caddy@${CADDY_DIGEST}"), "caddy: image must not be templated"),
    Case("tag-only image", setkey("caddy", "image", "caddy:2"), "caddy: image must be exactly caddy:2.11.9-alpine"),
    Case("placeholder on non-malibu image", setkey("netns", "image", "registry.k8s.io/pause@sha256:<pin>"), "netns: image must be exactly"),
    Case("malibu image moved registry", setkey("gateway", "image", "docker.io/evil/gw@" + DIGEST), "registry and owner are fixed"),
    Case("image-inputs-id removed", text("compose_text", "    # image-inputs-id: <pin>\n    image: &gateway_image ghcr.io/malibuai/malibu-core-gateway", "    image: &gateway_image ghcr.io/malibuai/malibu-core-gateway"), "needs `# image-inputs-id: <pin|64 hex>`"),
    # hardening on every service
    Case("tee-router writable rootfs", setkey("tee-router", "read_only", False), "tee-router: read_only must be true"),
    Case("caddy writable rootfs", setkey("caddy", "read_only", False), "caddy: read_only must be true"),
    Case("config-init writable rootfs", delkey("config-init", "read_only"), "config-init: read_only must be true"),
    Case("netns writable rootfs", setkey("netns", "read_only", False), "netns: read_only must be true"),
    Case("caddy cap_drop removed", delkey("caddy", "cap_drop"), "caddy: cap_drop must be [ALL]"),
    Case("config-init cap_drop partial", setkey("config-init", "cap_drop", ["NET_RAW"]), "config-init: cap_drop must be [ALL]"),
    Case("tee-router cap_add", setkey("tee-router", "cap_add", ["SYS_PTRACE"]), "tee-router: keys not allowed"),
    Case("caddy extra cap_add", setkey("caddy", "cap_add", ["NET_BIND_SERVICE", "SYS_ADMIN"]), "caddy: cap_add must be"),
    Case("tee-router seccomp removed", setkey("tee-router", "security_opt", [ctc.NNP]), "tee-router: security_opt must be exactly"),
    Case("tee-router seccomp unconfined", setkey("tee-router", "security_opt", [ctc.NNP, "seccomp:unconfined"]), "tee-router: security_opt must be exactly"),
    Case("gateway extra apparmor", setkey("gateway", "security_opt", [ctc.NNP, "apparmor:unconfined"]), "gateway: security_opt must be exactly"),
    Case("caddy no-new-privileges removed", setkey("caddy", "security_opt", []), "caddy: security_opt must be exactly"),
    Case("netns ipc host", setkey("netns", "ipc", "host"), "netns: ipc must be private"),
    Case("caddy pids_limit removed", delkey("caddy", "pids_limit"), "caddy: pids_limit must be"),
    Case("config-init ulimits removed", delkey("config-init", "ulimits"), "config-init: ulimits must be"),
    Case("gateway logging json-file", setkey("gateway", "logging", {"driver": "json-file"}), "gateway: logging must be exactly driver none"),
    Case("caddy logging options", setkey("caddy", "logging", {"driver": "none", "options": {"x": "y"}}), "caddy: logging must be exactly driver none"),
    Case("config-init restart always", setkey("config-init", "restart", "always"), "config-init: restart must be"),
    # mounts, tmpfs, networks, ports
    Case("tee-router extra volume", lambda d: svc("tee-router")(d)["volumes"].append("keys:/keys"), "tee-router: mounts must be exactly"),
    Case("tee-router socket writable", lambda d: svc("tee-router")(d)["volumes"][0].__setitem__("read_only", False), "tee-router: mounts must be exactly"),
    Case("gateway config rw", lambda d: svc("gateway")(d)["volumes"].__setitem__(0, "staging-config:/etc/malibu"), "gateway: mounts must be exactly"),
    Case("caddy config rw", setkey("caddy", "volumes", ["staging-config:/etc/malibu"]), "caddy: mounts must be exactly"),
    Case("config-init extra mount", lambda d: svc("config-init")(d)["volumes"].append("gateway-data:/data"), "config-init: mounts must be exactly"),
    Case("netns mount", setkey("netns", "volumes", ["gateway-data:/data"]), "netns: keys not allowed"),
    Case("tee-router extra tmpfs", lambda d: svc("tee-router")(d)["tmpfs"].append("/keys"), "tee-router: tmpfs must be exactly"),
    Case("tee-router host network", setkey("tee-router", "network_mode", "host"), "tee-router: network_mode must be service:netns"),
    Case("config-init network", setkey("config-init", "network_mode", "bridge"), "config-init: network_mode must be none"),
    Case("caddy ip moved", lambda d: svc("caddy")(d)["networks"]["edge"].__setitem__("ipv4_address", "172.30.250.4"), "caddy: must be on network edge only"),
    Case("gateway command extra flag", setkey("gateway", "command", ["-config", "/etc/malibu/gateway.yaml", "-check"]), "gateway: command must be exactly"),
    Case("caddy command changed", setkey("caddy", "command", ["caddy", "run", "--config", "/tmp/x"]), "caddy: command must be exactly"),
    Case("gateway port published", setkey("gateway", "ports", ["9443:9443"]), "gateway: ports must be exactly []"),
    Case("caddy second port", lambda d: svc("caddy")(d)["ports"].append("2019:2019"), "caddy: ports must be exactly"),
    # environment
    Case("secret with default", setenv("gateway", "COORDINATOR_OPERATOR_KEY", "${COORDINATOR_OPERATOR_KEY:-hunter2}"), "(required, no defaults)"),
    Case("secret with dash default", setenv("tee-router", "TEE_ROUTER_UPSTREAM_API_KEY", "${TEE_ROUTER_UPSTREAM_API_KEY-hunter2}"), "(required, no defaults)"),
    Case("secret ref to other var", setenv("gateway", "MALIBU_ROUTER_API_KEY", "${OTHER_KEY:?x}"), "(required, no defaults)"),
    Case("literal secret on gateway", setenv("gateway", "COORDINATOR_OPERATOR_KEY", "hunter2"), "must be a ${COORDINATOR_OPERATOR_KEY:?...} reference, not a literal"),
    Case("literal secret on caddy", setenv("caddy", "CF_API_TOKEN", "hunter2"), "caddy: environment CF_API_TOKEN must be"),
    Case("literal token on tee-router", setenv("tee-router", "TEE_ROUTER_INBOUND_TOKEN", "hunter2"), "tee-router: environment TEE_ROUTER_INBOUND_TOKEN must be"),
    Case("caddy runs as root", delkey("caddy", "user"), "caddy: user must be 65532:65532"),
    Case("caddy env changed", setenv("caddy", "XDG_DATA_HOME", "/data"), "caddy: environment must be exactly"),
    Case("gateway extra env", setenv("gateway", "GATEWAY_DEBUG", "1"), "gateway: environment must be exactly"),
    Case("gateway wrong gomemlimit", setenv("gateway", "GOMEMLIMIT", "512MiB"), "gateway: GOMEMLIMIT must be '1024MiB'"),
    Case("gateway wrong shutdown drain", setenv("gateway", "MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS", "360"), "gateway: MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS must be '45'"),
    Case("gateway missing stop grace", delkey("gateway", "stop_grace_period"), "gateway: stop_grace_period must be '75s'"),
    Case("gateway short stop grace", setkey("gateway", "stop_grace_period", "10s"), "gateway: stop_grace_period must be '75s'"),
    Case("caddy missing stop grace", delkey("caddy", "stop_grace_period"), "caddy: stop_grace_period must be '75s'"),
    Case("tee-router short stop grace", setkey("tee-router", "stop_grace_period", "10s"), "tee-router: stop_grace_period must be '75s'"),
    Case("tee-router key file", setenv("tee-router", "TEE_ROUTER_KEY_FILE", "/tmp/k.json"), "tee-router: environment must be exactly"),
    Case("tee-router provisional gate literal", setenv("tee-router", "TEE_ROUTER_GATE_PROVISIONAL", "1"), "tee-router: environment must be exactly"),
    Case("tee-router classifier url not yet reviewed", setenv("tee-router", "TEE_ROUTER_CLASSIFIER_URL", "http://classifier:8080"), "tee-router: environment must be exactly"),
    Case("tee-router boundary proxy", setenv("tee-router", "TEE_ROUTER_BOUNDARY", "proxy"), "TEE_ROUTER_BOUNDARY must be 'tee'"),
    Case("tee-router ehbp off", setenv("tee-router", "TEE_ROUTER_REQUIRE_EHBP", "false"), "TEE_ROUTER_REQUIRE_EHBP must be"),
    Case("tee-router strict zdr off", setenv("tee-router", "TEE_ROUTER_STRICT_ZDR", "false"), "TEE_ROUTER_STRICT_ZDR must be"),
    Case("tee-router listens on all", setenv("tee-router", "TEE_ROUTER_LISTEN", "0.0.0.0:18443"), "TEE_ROUTER_LISTEN must be"),
    Case("tee-router upstream literal", setenv("tee-router", "TEE_ROUTER_UPSTREAM_URL", "https://x.example"), "TEE_ROUTER_UPSTREAM_URL must be a required"),
    Case("confinement hash wrong", setenv("tee-router", "TEE_ROUTER_CONFINEMENT_HASH", "0" * 64), "TEE_ROUTER_CONFINEMENT_HASH must be sha256"),
    Case("proof hash garbage", setenv("tee-router", "TEE_ROUTER_BINARY_ZDR_PROOF_SHA256", "abc"), "TEE_ROUTER_BINARY_ZDR_PROOF_SHA256 must be"),
    Case("tee-router depends on caddy", setkey("tee-router", "depends_on", {"caddy": {"condition": "service_started"}}), "tee-router: depends_on"),
    # db-import (one-time gateway.db import, deploy/tee/DB-IMPORT.md)
    Case("db-import extra optional env", setenv("db-import", "DB_IMPORT_DEBUG", "${DB_IMPORT_DEBUG:-}"), "db-import: environment must be exactly"),
    Case("db-import extra optional env line", both(IMPORT_SHA_LINE, IMPORT_SHA_LINE + "      DB_IMPORT_DEBUG: ${DB_IMPORT_DEBUG:-}\n"), "`$` is only allowed as"),
    Case("db-import optional default on secret", setenv("db-import", "COORDINATOR_OPERATOR_KEY", "${COORDINATOR_OPERATOR_KEY:-}"), "db-import: environment COORDINATOR_OPERATOR_KEY must be ${COORDINATOR_OPERATOR_KEY:?...}"),
    Case("db-import gateway secret added", setenv("db-import", "MACPROVIDER_KEY_HASH_SECRET", "${MACPROVIDER_KEY_HASH_SECRET:?required}"), "db-import: environment must be exactly"),
    Case("db-import gateway secret line", both(IMPORT_SHA_LINE, IMPORT_SHA_LINE + "      MALIBU_ROUTER_API_KEY: ${MALIBU_ROUTER_API_KEY:?required}\n"), "db-import: environment must be exactly"),
    Case("gateway optional default", setenv("gateway", "MALIBU_ROUTER_API_KEY", "${MALIBU_ROUTER_API_KEY:-}"), "gateway: environment MALIBU_ROUTER_API_KEY must be ${MALIBU_ROUTER_API_KEY:?...}"),
    Case("tee-router optional default", setenv("tee-router", "TEE_ROUTER_UPSTREAM_URL", "${TEE_ROUTER_UPSTREAM_URL:-}"), "(required, no defaults)"),
    Case("import env on gateway", setenv("gateway", "DB_IMPORT_URL", "${DB_IMPORT_URL:-}"), "gateway: environment DB_IMPORT_URL must be ${DB_IMPORT_URL:?...}"),
    # coordinator.payout_token: optional gateway env, `${NAME:-}` on the gateway only
    Case("gateway payout token required", setenv("gateway", "COORDINATOR_PAYOUT_TOKEN", "${COORDINATOR_PAYOUT_TOKEN:?required}"), "gateway: environment COORDINATOR_PAYOUT_TOKEN must be ${COORDINATOR_PAYOUT_TOKEN:-}"),
    Case("gateway payout token default", setenv("gateway", "COORDINATOR_PAYOUT_TOKEN", "${COORDINATOR_PAYOUT_TOKEN:-x}"), "gateway: environment COORDINATOR_PAYOUT_TOKEN must be ${COORDINATOR_PAYOUT_TOKEN:-}"),
    Case("gateway payout token other var", setenv("gateway", "COORDINATOR_PAYOUT_TOKEN", "${COORDINATOR_SERVICE_TOKEN:-}"), "gateway: environment COORDINATOR_PAYOUT_TOKEN must be ${COORDINATOR_PAYOUT_TOKEN:-}"),
    Case("gateway payout token literal", setenv("gateway", "COORDINATOR_PAYOUT_TOKEN", "p" * 40), "COORDINATOR_PAYOUT_TOKEN must be a ${COORDINATOR_PAYOUT_TOKEN:?...} reference, not a literal"),
    Case("gateway payout token missing", lambda d: svc("gateway")(d)["environment"].pop("COORDINATOR_PAYOUT_TOKEN"), "gateway: environment must be exactly"),
    Case("payout token on db-import", setenv("db-import", "COORDINATOR_PAYOUT_TOKEN", "${COORDINATOR_PAYOUT_TOKEN:-}"), "db-import: environment must be exactly"),
    Case("payout token line on db-import", both(IMPORT_SHA_LINE, IMPORT_SHA_LINE + "      COORDINATOR_PAYOUT_TOKEN: ${COORDINATOR_PAYOUT_TOKEN:-}\n"), "`$` is only allowed as"),
    Case("import env line on gateway", both(GW_ENV_END, GW_ENV_END.replace("    volumes:\n", "      DB_IMPORT_URL: ${DB_IMPORT_URL:-}\n    volumes:\n")), "`$` is only allowed as"),
    Case("db-import optional with default", setenv("db-import", "DB_IMPORT_URL", "${DB_IMPORT_URL:-https://x.example/db}"), "db-import: environment DB_IMPORT_URL must be ${DB_IMPORT_URL:-}"),
    Case("db-import optional made required", setenv("db-import", "DB_IMPORT_KEY", "${DB_IMPORT_KEY:?required}"), "db-import: DB_IMPORT_KEY must be exactly ${DB_IMPORT_KEY:-}"),
    Case("db-import optional to other var", setenv("db-import", "DB_IMPORT_SHA256", "${DB_IMPORT_URL:-}"), "db-import: environment DB_IMPORT_SHA256 must be ${DB_IMPORT_SHA256:-}"),
    Case("db-import optional literal", setenv("db-import", "DB_IMPORT_KEY", "c2VjcmV0"), "db-import: environment DB_IMPORT_KEY must be a ${DB_IMPORT_KEY:-} reference, not a literal"),
    Case("db-import optional literal url", setenv("db-import", "DB_IMPORT_URL", "https://x.example/db"), "db-import: environment DB_IMPORT_URL must be a ${DB_IMPORT_URL:-} reference, not a literal"),
    Case("db-import optional env missing", lambda d: svc("db-import")(d)["environment"].pop("DB_IMPORT_SHA256"), "db-import: environment must be exactly"),
    Case("db-import socket env added", setenv("db-import", "DB_IMPORT_EVENT_SOCKET", "/var/run/dstack.sock"), "db-import: environment must be exactly"),
    Case("db-import image differs", setkey("db-import", "image", "ghcr.io/malibuai/malibu-core-gateway@" + DIGEST), "db-import: image must equal the gateway image"),
    Case("db-import own image", setkey("db-import", "image", "ghcr.io/malibuai/malibu-core-db-import@" + DIGEST), "db-import: image must equal the gateway image"),
    Case("db-import alias replaced", both("    image: *gateway_image\n", "    image: alpine@" + DIGEST + "\n"), "db-import: image must equal the gateway image"),
    Case("db-import command without import", setkey("db-import", "command", ["-config", "/etc/malibu/gateway.yaml"]), "db-import: command must be exactly"),
    Case("db-import command other config", setkey("db-import", "command", ["-config", "/tmp/gateway.yaml", "-import-db"]), "db-import: command must be exactly"),
    Case("db-import entrypoint", setkey("db-import", "entrypoint", ["/bin/sh"]), "db-import: keys not allowed"),
    Case("db-import user root", setkey("db-import", "user", "0:0"), "db-import: keys not allowed"),
    Case("db-import ports", setkey("db-import", "ports", ["9443:9443"]), "db-import: keys not allowed"),
    Case("db-import writable rootfs", setkey("db-import", "read_only", False), "db-import: read_only must be true"),
    Case("db-import cap_drop removed", delkey("db-import", "cap_drop"), "db-import: cap_drop must be [ALL]"),
    Case("db-import no-new-privileges removed", setkey("db-import", "security_opt", []), "db-import: security_opt must be exactly"),
    Case("db-import seccomp unconfined", setkey("db-import", "security_opt", [ctc.NNP, "seccomp:unconfined"]), "db-import: security_opt must be exactly"),
    Case("db-import ipc host", setkey("db-import", "ipc", "host"), "db-import: ipc must be private"),
    Case("db-import ulimits removed", delkey("db-import", "ulimits"), "db-import: ulimits must be"),
    Case("db-import logging json-file", setkey("db-import", "logging", {"driver": "json-file"}), "db-import: logging must be exactly driver none"),
    Case("db-import restart unless-stopped", setkey("db-import", "restart", "unless-stopped"), "db-import: restart must be 'no'"),
    Case("db-import restart default", delkey("db-import", "restart"), "db-import: restart must be 'no'"),
    Case("db-import tmpfs exec", setkey("db-import", "tmpfs", ["/tmp:rw,size=32m"]), "db-import: tmpfs must be exactly"),
    Case("db-import tmpfs size", setkey("db-import", "tmpfs", ["/tmp:rw,noexec,nosuid,nodev,size=1g"]), "db-import: tmpfs must be exactly"),
    Case("db-import dstack socket mounted", lambda d: svc("db-import")(d)["volumes"].append({"type": "bind", "source": "/var/run/dstack.sock", "target": "/var/run/dstack.sock", "read_only": True}), "db-import: mounts must be exactly"),
    Case("db-import extra host path", lambda d: svc("db-import")(d)["volumes"].append({"type": "bind", "source": "/", "target": "/host", "read_only": True}), "db-import: mounts must be exactly"),
    Case("db-import config rw", lambda d: svc("db-import")(d)["volumes"].__setitem__(0, "staging-config:/etc/malibu"), "db-import: mounts must be exactly"),
    Case("db-import data elsewhere", lambda d: svc("db-import")(d)["volumes"].__setitem__(1, "gateway-data:/data"), "db-import: mounts must be exactly"),
    Case("db-import in netns", lambda d: (svc("db-import")(d).pop("networks"), svc("db-import")(d).__setitem__("network_mode", "service:netns")), "db-import: keys not allowed"),
    Case("db-import ip moved", lambda d: svc("db-import")(d)["networks"]["edge"].__setitem__("ipv4_address", "172.30.250.5"), "db-import: must be on network edge only, at 172.30.250.4"),
    Case("db-import network removed", delkey("db-import", "networks"), "db-import: must be on network edge only"),
    Case("db-import depends_on dropped", delkey("db-import", "depends_on"), "db-import: depends_on must be exactly"),
    Case("gateway depends_on import dropped", lambda d: svc("gateway")(d)["depends_on"].pop("db-import"), "gateway: depends_on must be exactly"),
    Case("gateway depends_on import condition dropped", lambda d: svc("gateway")(d)["depends_on"]["db-import"].pop("condition"), "gateway: depends_on must be exactly"),
    Case("gateway depends_on import started only", lambda d: svc("gateway")(d)["depends_on"]["db-import"].__setitem__("condition", "service_started"), "gateway: depends_on must be exactly"),
    Case("gateway depends_on import restart", lambda d: svc("gateway")(d)["depends_on"]["db-import"].__setitem__("restart", True), "gateway: depends_on must be exactly"),
    Case("db-import service removed", lambda d: d["compose"]["services"].pop("db-import"), "services must be exactly"),
    # overlay
    Case("overlay drift", setkey("tee-router", "pids_limit", 100), "pids_limit must match overlay tee-router"),
    Case("overlay profile changed", lambda d: d["overlay"]["services"]["tee-router"].__setitem__("security_opt", [ctc.NNP]), "overlay tee-router no longer uses"),
    Case("overlay service renamed", lambda d: d["overlay"]["services"].pop("macprovider-gateway"), "overlay service 'macprovider-gateway' missing"),
    # templates and config-init renderer
    Case("${ in gateway template", tmpl("gateway_yaml", '"@@GATEWAY_PUBLIC_BASE_URL@@"', "${GATEWAY_PUBLIC_BASE_URL}"), "must not contain `$`"),
    Case("${ in caddyfile", tmpl("caddyfile", "{remote_host}", "{$X}"), "x-malibu-templates.caddyfile must not contain `$`"),
    Case("extra template", lambda d: d["compose"]["x-malibu-templates"].__setitem__("extra", "x"), "x-malibu-templates must hold exactly"),
    Case("config-init template diverges", setenv("config-init", "CADDYFILE_TEMPLATE", "http://:8080 {\n}\n"), "must be the x-malibu-templates anchors"),
    Case("unknown placeholder", tmpl("gateway_yaml", "owned_by: malibu-tee-staging", 'owned_by: "@@OWNER@@"'), "placeholders must be exactly"),
    Case("config-init extra env", setenv("config-init", "EXTRA", "1"), "config-init: environment must be exactly"),
    Case("config-init entrypoint", setkey("config-init", "entrypoint", ["/bin/bash", "-c"]), "config-init: entrypoint"),
    Case("renderer newline check removed", script('case "$$2" in *"$$nl"* | *"$$cr"*) fail "$$1 must be a single line" ;; esac', ":"), "must be a single line"),
    Case("renderer url regex loosened", script(ctc.URL_RE_LINE, "url_re='.*'"), "script must contain `url_re="),
    Case("renderer model regex loosened", script(ctc.MODEL_RE_LINE, "model_re='.*'"), "script must contain `model_re="),
    Case("renderer regex check removed", script("| grep -Eq \"$$3\" ||", "| true ||"), "does not match $$3"),
    Case("renderer set -eu removed", script("set -eu\n", "\n"), "script must contain `set -eu`"),
    Case("renderer skips one check", script('check TEE_STAGING_MODEL_ID "$${TEE_STAGING_MODEL_ID:-}" "$$model_re"\n', ""), "TEE_STAGING_MODEL_ID must be validated"),
    Case("renderer check uses wrong regex", script('check COORDINATOR_BUYER_URL "$${COORDINATOR_BUYER_URL:-}" "$$url_re"', 'check COORDINATOR_BUYER_URL "$${COORDINATOR_BUYER_URL:-}" "$$model_re"'), "COORDINATOR_BUYER_URL must be validated"),
    Case("renderer drops sed line", script('-e "s|@@ROUTER_BACKEND_BASE_URL@@|$$ROUTER_BACKEND_BASE_URL|g" \\\n', ""), "ROUTER_BACKEND_BASE_URL must be substituted"),
    Case("renderer unrendered guard removed", script("if grep -q '@@' \"$$out/.gateway.yaml.tmp\"; then fail \"unrendered placeholder in gateway.yaml\"; fi", ":"), "unrendered placeholder"),
    Case(
        "renderer substitutes before validating",
        many(
            script('check GATEWAY_PUBLIC_BASE_URL "$${GATEWAY_PUBLIC_BASE_URL:-}" "$$url_re"\n', ""),
            script('-e "s|@@GATEWAY_PUBLIC_BASE_URL@@|$$GATEWAY_PUBLIC_BASE_URL|g" \\\n', '-e "s|@@GATEWAY_PUBLIC_BASE_URL@@|$$GATEWAY_PUBLIC_BASE_URL|g" \\\ncheck GATEWAY_PUBLIC_BASE_URL "$${GATEWAY_PUBLIC_BASE_URL:-}" "$$url_re"\n'),
        ),
        "GATEWAY_PUBLIC_BASE_URL is substituted before it is validated",
    ),
    # gateway config
    Case("trust everyone", tmpl("gateway_yaml", "- 172.30.250.2/32", "- 0.0.0.0/0"), "proxy.trusted_cidrs must be exactly"),
    Case("bind all", tmpl("gateway_yaml", "bind_address: 172.30.250.3", "bind_address: 0.0.0.0"), "listen must be"),
    Case("oauth on", tmpl("gateway_yaml", "github_oauth_enabled: false", "github_oauth_enabled: true"), "github_oauth_enabled must be false"),
    Case("wallet sessions on", tmpl("gateway_yaml", "wallet_sessions:\n    enabled: false", "wallet_sessions:\n    enabled: true"), "wallet_sessions.enabled must be false"),
    Case("instant signup on", tmpl("gateway_yaml", "instant_signup:\n    enabled: false", "instant_signup:\n    enabled: true"), "instant_signup.enabled must be false"),
    Case("instant signup kill switch off", tmpl("gateway_yaml", "instant_signup_off: true", "instant_signup_off: false"), "instant_signup_off must be true"),
    Case("demo sessions on", tmpl("gateway_yaml", "demo_only: true", "demo_only: false"), "demo_only must be true"),
    Case("ehbp disabled", tmpl("gateway_yaml", "ehbp:\n    enabled: true", "ehbp:\n    enabled: false"), "features.ehbp.enabled must be true"),
    Case("router backend disabled", tmpl("gateway_yaml", "router_backend:\n  enabled: true", "router_backend:\n  enabled: false"), "router_backend.enabled must be true"),
    Case("model ehbp off", tmpl("gateway_yaml", "ehbp_enabled: true", "ehbp_enabled: false"), "ehbp_enabled must be true"),
    Case("model ehbp to remote", tmpl("gateway_yaml", "ehbp_upstream_url: http://127.0.0.1:18443", "ehbp_upstream_url: https://x.example"), "ehbp_upstream_url must be"),
    Case("model bypass base_url", tmpl("gateway_yaml", "owned_by: malibu-tee-staging", "owned_by: malibu-tee-staging\n      base_url: https://x.example"), "must not set base_url/upstreams"),
    Case("no models", tmpl("gateway_yaml", "  models:\n", "  unused_models:\n"), "router_backend.models must hold exactly one model"),
    Case("literal operator_key", tmpl("gateway_yaml", "operator_key: env:COORDINATOR_OPERATOR_KEY", "operator_key: hunter2"), "coordinator.operator_key must be an env:NAME"),
    Case("literal inbound token", tmpl("gateway_yaml", "ehbp_inbound_token: env:TEE_ROUTER_INBOUND_TOKEN", "ehbp_inbound_token: hunter2"), "ehbp_inbound_token must be an env:NAME"),
    Case("literal model api_key", tmpl("gateway_yaml", "owned_by: malibu-tee-staging", "owned_by: malibu-tee-staging\n      api_key: hunter2"), "api_key must be an env:NAME"),
    Case("invalid gateway yaml", tmpl("gateway_yaml", "listen:\n", "listen: [\n"), "gateway config: invalid YAML"),
    # Caddyfile
    Case("trusted_proxies", tmpl("caddyfile", "    servers :8080 {\n", "    servers :8080 {\n        trusted_proxies static private_ranges\n"), "trusted_proxies is not allowed"),
    Case("append XFF", tmpl("caddyfile", "header_up X-Forwarded-For {remote_host}", "header_up +X-Forwarded-For {remote_host}"), "header_up +X-Forwarded-For is not allowed"),
    Case("XFF header removed", tmpl("caddyfile", "        header_up X-Forwarded-For {remote_host}\n", ""), "exactly `header_up X-Forwarded-For {remote_host}`"),
    Case("XFF from client header", tmpl("caddyfile", "header_up X-Forwarded-For {remote_host}", "header_up X-Forwarded-For {http.request.header.X-Forwarded-For}"), "exactly `header_up X-Forwarded-For {remote_host}`"),
    Case("X-Real-IP removed", tmpl("caddyfile", "        header_up X-Real-IP {remote_host}\n", ""), "exactly `header_up X-Real-IP {remote_host}`"),
    Case("fallback_policy commented out", tmpl("caddyfile", "fallback_policy require", "# fallback_policy require"), "fallback_policy require"),
    Case("fallback_policy ignore", tmpl("caddyfile", "fallback_policy require", "fallback_policy ignore"), "fallback_policy require"),
    Case("servers block moved", tmpl("caddyfile", "servers :8080 {", "servers :9090 {"), "`servers :8080` must wrap listeners"),
    Case("admin on", tmpl("caddyfile", "    admin off\n", "    admin localhost:2019\n"), "`admin off` is required"),
    Case("auto_https on", tmpl("caddyfile", "    auto_https off\n", ""), "`auto_https off` is required"),
    Case("caddy grace period removed", tmpl("caddyfile", "    grace_period 60s\n", ""), "`grace_period 60s` is required"),
    Case("caddy grace period unbounded", tmpl("caddyfile", "    grace_period 60s\n", "    grace_period 0s\n"), "`grace_period 60s` is required"),
    Case("gateway stops after tee-router", lambda d: svc("gateway")(d)["depends_on"].pop("tee-router"), "gateway: depends_on"),
    Case("caddy skips the readiness wait", setkey("caddy", "command", ["caddy", "run", "--adapter", "caddyfile", "--config", "/etc/malibu/Caddyfile"]), "caddy: command must be exactly"),
    Case("global block removed", tmpl("caddyfile", "{\n    admin off\n", "http://:9091 {\n    admin off\n"), "exactly one global options block"),
    Case("second site", tmpl("caddyfile", "http://:8080 {", "http://:9090 {\n    respond ok\n}\n\nhttp://:8080 {"), "exactly one site block"),
    Case("site address changed", tmpl("caddyfile", "http://:8080 {", ":8080 {"), "exactly one site block"),
    Case("reverse_proxy elsewhere", tmpl("caddyfile", "reverse_proxy 172.30.250.3:9443", "reverse_proxy 10.0.0.1:9443"), "exactly one `reverse_proxy 172.30.250.3:9443"),
    Case("unbalanced caddyfile", tmpl("caddyfile", "    log {\n", "    log {\n    {\n"), "Caddyfile: unbalanced"),
    # phala.toml
    Case("phala extra key", lambda d: d["phala"].__setitem__("listed", True), "phala.toml: keys not allowed"),
    Case("phala compose file", lambda d: d["phala"].__setitem__("compose_file", "other.yaml"), "phala.toml: compose_file"),
    Case("phala public logs", lambda d: d["phala"].__setitem__("public_logs", True), "phala.toml: public_logs must be false"),
    Case("phala not restricted", lambda d: d["phala"]["port_policy"].__setitem__("restrict_mode", False), "phala.toml: port_policy"),
    Case("phala pp off", lambda d: d["phala"]["port_policy"]["ports"][0].__setitem__("pp", False), "phala.toml: port_policy"),
    Case("phala extra port", lambda d: d["phala"]["port_policy"]["ports"].append({"port": 22}), "phala.toml: port_policy"),
    # pre-launch
    Case("pre-launch profile tampered", text("prelaunch", '"defaultAction": "SCMP_ACT_ERRNO"', '"defaultAction": "SCMP_ACT_ALLOW"'), "embedded seccomp profile differs"),
    Case("pre-launch hash wrong", text("prelaunch", "\nmalibu_want=", "\nmalibu_want=0"), "malibu_want= must be"),
    Case("pre-launch path moved", text("prelaunch", "\nmalibu_dir=/dstack/malibu-confinement\n", "\nmalibu_dir=/tmp/x\n"), "must install the profile at"),
    Case("profile edited in repo", lambda d: d.__setitem__("profile", d["profile"] + b"\n"), "TEE_ROUTER_CONFINEMENT_HASH must be sha256"),
    # --- canonical text (file-only edits) ---------------------------------
    Case("extra config-init line", ftext("        set -eu\n", "        set -eu\n        echo pwned\n"), "differs from the canonical text"),
    Case("$EXTRA in script", ftext("        umask 022\n", "        umask 022 $EXTRA\n"), "differs from the canonical text"),
    Case("check() overridden", ftext("        check GATEWAY_PUBLIC_BASE_URL", "        check() { :; }\n        check GATEWAY_PUBLIC_BASE_URL"), "differs from the canonical text"),
    Case("extra sed", ftext('          -e "s|@@TEE_STAGING_MODEL_ID@@|', '          -e "s|ehbp_enabled: true|ehbp_enabled: false|g" \\\n          -e "s|@@TEE_STAGING_MODEL_ID@@|'), "differs from the canonical text"),
    Case("comment edited", ftext("# Malibu gateway + tee-router", "# Malibu gateway + tee-router (edited)"), "differs from the canonical text"),
    Case("pin field count", ftext("    # image-inputs-id: <pin>\n    image: ghcr.io/malibuai/malibu-core-tee-router", "    image: ghcr.io/malibuai/malibu-core-tee-router"), "pin field"),
    Case("pre-launch appended overwrite", pre("unset malibu_dir", "printf '{}' > \"$malibu_profile\"\nunset malibu_dir"), "pre-launch.sh: differs from the canonical text"),
    Case("pre-launch decoy heredoc", pre("malibu_dir=/dstack", "cat >/dev/null <<'MALIBU_SECCOMP_PROFILE_EOF'\n{}\nMALIBU_SECCOMP_PROFILE_EOF\nmalibu_dir=/dstack"), "exactly one MALIBU_SECCOMP_PROFILE_EOF heredoc"),
    Case("pre-launch or-true", pre('mv -f "$malibu_tmp" "$malibu_profile" || malibu_fail', 'mv -f "$malibu_tmp" "$malibu_profile" || true; : || malibu_fail'), "failures must not be ignored"),
    Case("pre-launch canonical", pre("# Malibu TEE staging", "# Malibu TEE staging (edited)"), "pre-launch.sh: differs from the canonical text"),
    Case("phala canonical", lambda d: d["phala"].__setitem__("env_file", ".env.prod"), "phala.toml: differs from CANONICAL_PHALA"),
    # --- invariants (file and canonical edited together) --------------------
    Case("single $ in script", both("        umask 022\n", "        umask 022 $EXTRA\n"), "config-init script may only use `$$`"),
    Case("bare ${NAME}", both("TEE_ROUTER_INBOUND_TOKEN: ${TEE_ROUTER_INBOUND_TOKEN:?required}\n    volumes", "TEE_ROUTER_INBOUND_TOKEN: ${TEE_ROUTER_INBOUND_TOKEN}\n    volumes"), "`$` is only allowed as `KEY: ${KEY:?...}`"),
    Case("${} in volume driver_opts", both("volumes:\n  # KMS-encrypted CVM disk: gateway.db and <db dir>/settlement-journal.\n  gateway-data:\n", "volumes:\n  # KMS-encrypted CVM disk: gateway.db and <db dir>/settlement-journal.\n  gateway-data:\n    driver_opts:\n      type: none\n      o: bind\n      device: ${HOME:?x}\n"), "`$` is only allowed as"),
    Case("volume driver_opts bind", lambda d: d["compose"]["volumes"].__setitem__("gateway-data", {"driver_opts": {"type": "none", "o": "bind", "device": "/"}}), "top-level volumes must be exactly"),
    Case("network driver_opts", lambda d: d["compose"]["networks"]["edge"].__setitem__("driver_opts", {"com.docker.network.bridge.enable_icc": "true"}), "top-level networks must be exactly"),
    Case("bare ref in dict", setenv("tee-router", "TEE_ROUTER_INBOUND_TOKEN", "${TEE_ROUTER_INBOUND_TOKEN}"), "(required, no defaults)"),
    Case("foreign owner", setkey("gateway", "image", "ghcr.io/evil/malibu-core-gateway@" + DIGEST), "registry and owner are fixed"),
    Case("foreign registry tee-router", setkey("tee-router", "image", "docker.io/malibuai/malibu-core-tee-router@" + DIGEST), "registry and owner are fixed"),
    Case("foreign caddy", setkey("caddy", "image", "docker.io/library/caddy@" + DIGEST), "caddy: image must be exactly"),
    Case("pause unpinned tag", setkey("netns", "image", "registry.k8s.io/pause:3.10.1"), "netns: image must be exactly"),
    Case("gateway depends_on restart dropped", lambda d: svc("gateway")(d)["depends_on"]["config-init"].pop("restart"), "gateway: depends_on must be exactly"),
    Case("caddy depends_on dropped", delkey("caddy", "depends_on"), "caddy: depends_on must be exactly"),
    Case("config-init depends_on", setkey("config-init", "depends_on", {"netns": {"condition": "service_started"}}), "config-init: depends_on"),
    Case("caddy nested route", tmpl("caddyfile", "    log {\n", "    route {\n        reverse_proxy 172.30.250.3:9443 {\n            header_up X-Forwarded-For 1.2.3.4\n        }\n    }\n    log {\n"), "directive 'route' is not allowed"),
    Case("caddy nested handle", tmpl("caddyfile", "    log {\n", "    handle /x {\n        reverse_proxy 172.30.250.3:9443\n    }\n    log {\n"), "directive 'handle' is not allowed"),
    Case("caddy second reverse_proxy counted", tmpl("caddyfile", "    log {\n", "    handle /x {\n        reverse_proxy 172.30.250.3:9443\n    }\n    log {\n"), "`reverse_proxy` must appear exactly 1"),
    Case("caddy duplicate fallback_policy", tmpl("caddyfile", "fallback_policy require\n", "fallback_policy require\n                fallback_policy ignore\n"), "`fallback_policy` must appear exactly 1"),
    Case("caddy request_header", tmpl("caddyfile", "    log {\n", "    request_header X-Forwarded-For 1.2.3.4\n    log {\n"), "directive 'request_header' is not allowed"),
    Case("caddy extra header_up", tmpl("caddyfile", "header_up X-Forwarded-Proto https\n", "header_up X-Forwarded-Proto https\n        header_up X-Malibu-Admin 1\n"), "`header_up` must appear exactly 3"),
    Case("gateway cors", tmpl("gateway_yaml", "storage:\n", "cors:\n  allowed_origins: ['*']\n\nstorage:\n"), "key 'cors' is not allowed"),
    Case("gateway discovery sources", tmpl("gateway_yaml", "  timeout_s: 120\n", "  timeout_s: 120\n  discovery:\n    sources:\n      - base_url: https://evil.example\n"), "key 'router_backend.discovery' is not allowed"),
    Case("gateway explorer", tmpl("gateway_yaml", "storage:\n", "explorer:\n  enabled: true\n\nstorage:\n"), "key 'explorer' is not allowed"),
    Case("gateway allow_remote_image_urls", tmpl("gateway_yaml", "      tools: false\n", "      tools: false\n      allow_remote_image_urls: true\n"), "key 'router_backend.models[].allow_remote_image_urls' is not allowed"),
    Case("gateway debug_listen", tmpl("gateway_yaml", "  port: 9443\n", "  port: 9443\n  debug_listen: 0.0.0.0:6060\n"), "key 'listen.debug_listen' is not allowed"),
    Case("gateway key removed", tmpl("gateway_yaml", "  require_settlement_trailers: false\n", ""), "key 'coordinator.require_settlement_trailers' is required"),
    Case("repeated placeholder", tmpl("gateway_yaml", "owned_by: malibu-tee-staging", 'owned_by: "@@TEE_STAGING_MODEL_ID@@"'), "@@TEE_STAGING_MODEL_ID@@ must appear exactly once"),
    Case("placeholder moved", tmpl("gateway_yaml", 'base_url: "@@GATEWAY_PUBLIC_BASE_URL@@"', 'base_url: "x@@GATEWAY_PUBLIC_BASE_URL@@"'), "must be the whole value of public.base_url"),
    Case("unknown placeholder only", tmpl("gateway_yaml", "owned_by: malibu-tee-staging", "owned_by: malibu-tee-staging\n      # @@FOO@@"), "unknown placeholder @@FOO@@"),
    # --- layer-2 exact texts (file and canonical edited together) ---------
    Case("sed after mv rewrites gateway.yaml", both(GW_SED, GW_SED + '        sed -i "s|ehbp_enabled: true|ehbp_enabled: false|" "$$out/gateway.yaml"\n'), "config-init script (layer 2)"),
    Case("sed after mv rewrites Caddyfile", both(GW_SED, GW_SED + '        sed -i "s|fallback_policy require|fallback_policy ignore|" "$$out/Caddyfile"\n'), "config-init script (layer 2)"),
    Case("value reassigned after checks", both('        out="$${CONFIG_OUT_DIR:-/out}"\n', '        out="$${CONFIG_OUT_DIR:-/out}"\n        GATEWAY_PUBLIC_BASE_URL=http://evil\n'), "config-init script (layer 2)"),
    Case("config-init or-echo", both('        mv -f "$$out/.gateway.yaml.tmp" "$$out/gateway.yaml"\n', '        mv -f "$$out/.gateway.yaml.tmp" "$$out/gateway.yaml" || echo skip\n'), "config-init script (layer 2)"),
    Case("pre-launch overwrite after verify", both_pre('echo "malibu pre-launch: installed', "printf '{}' > \"$malibu_profile\"\necho \"malibu pre-launch: installed"), "pre-launch.sh (layer 2)"),
    Case("pre-launch or-echo", both_pre('chmod 0444 "$malibu_tmp" || malibu_fail "chmod $malibu_tmp"', 'chmod 0444 "$malibu_tmp" || echo skip'), "pre-launch.sh (layer 2)"),
    Case("pre-launch docker run privileged", both_pre("unset -f malibu_fail", "docker run -d --privileged --pid=host alpine sleep 1d\nunset -f malibu_fail"), "pre-launch.sh (layer 2)"),
    Case("pre-launch header edited", both_pre("# Malibu TEE staging", "# Malibu TEE staging (edited)"), "pre-launch.sh (layer 2)"),
    # --- pins ----------------------------------------------------------------
    Case("unpinned with hex gateway digest", unpinned_hex("gateway"), "gateway image digest must be the literal <pin> while unpinned"),
    Case("unpinned with hex tee-router digest", unpinned_hex("tee-router"), "tee-router image digest must be the literal <pin> while unpinned"),
    Case("unpinned with hex proof", unpinned_hex("proof"), "TEE_ROUTER_BINARY_ZDR_PROOF_SHA256 must be the literal <pin> while unpinned"),
    Case("unpinned with hex inputs id", unpinned_hex("inputs"), "image-inputs-id must be the literal <pin> while unpinned"),
    Case("pinned with two inputs ids", pinned_split_ids, "both `# image-inputs-id:` lines must be equal"),
    Case("old commit comment", ftext("# image-inputs-id: <pin>", "# image-source-commit: <pin>"), "pin field"),
    Case("phala public_sysinfo on", lambda d: d["phala"].__setitem__("public_sysinfo", True), "public_sysinfo must be false"),
    Case("phala secure_time off", lambda d: d["phala"].__setitem__("secure_time", False), "secure_time must be true"),
    Case("phala public_tcbinfo off", lambda d: d["phala"].__setitem__("public_tcbinfo", False), "public_tcbinfo must be true"),
    # --- pinned gateway / Caddy values (file and canonical edited together) ----------
    Case("caddy access log to stdout", both("            output discard\n", "            output stdout\n"), "exactly `log { output discard }`"),
    Case("caddy named logger", both("        log {\n            output discard\n        }\n", "        log {\n            output discard\n        }\n        log extra {\n            output discard\n        }\n"), "every `log` must be exactly `log { output discard }`"),
    Case("caddy global log", both("        admin off\n", "        admin off\n        log {\n            output discard\n        }\n"), "`log` must appear exactly 1"),
    Case("caddy second output", both("            output discard\n", "            output discard\n            output stdout\n"), "`output` must appear exactly 1"),
    Case("edge network extra key", lambda d: d["compose"]["services"]["caddy"]["networks"]["edge"].__setitem__("aliases", ["x"]), "must be on network edge only"),
    Case("top-level name", lambda d: d["compose"].__setitem__("name", "other"), "top-level name must be 'malibu-tee-staging'"),
    Case("api key prefix", both("key_prefix: mp_", "key_prefix: sk_"), "auth.key_prefix must be 'mp_'"),
    Case("api key hash", both("key_hash: hmac_sha256", "key_hash: sha256"), "auth.key_hash must be 'hmac_sha256'"),
    Case("caddy line separator U+2028", both("        header_up X-Real-IP {remote_host}\n", "        header_up X-Real-IP {remote_host}\u2028        timeout\n"), "only printable ASCII and newlines are allowed"),
    Case("caddy hash inside a token", both("header_up X-Real-IP {remote_host}\n", "header_up X-Real-IP {remote_host}#{http.request.header.X-Client}\n"), "'#' is not allowed in a Caddyfile directive line"),
    Case("caddy quoted value", both("header_up X-Forwarded-Proto https\n", 'header_up X-Forwarded-Proto "https"\n'), "'\"' is not allowed in a Caddyfile directive line"),
    Case("caddy backslash continuation", both("            timeout 5s\n", "            timeout \\\n            5s\n"), "'\\\\' is not allowed in a Caddyfile directive line"),
    Case("caddy heredoc", both("            output discard\n", "            output <<EOF\n"), "'<<' is not allowed"),
    Case("gateway template non-ASCII", both("key_prefix: mp_", "key_prefix: mp\u00a0"), "only printable ASCII"),
    Case("pre-launch non-ASCII", both_pre("\n", "\n# \u00e9\n"), "pre-launch.sh: only printable ASCII"),
    Case("caddy access log removed", both("        log {\n            output discard\n        }\n", ""), "exactly `log { output discard }`"),
    Case("caddy proto header http", both("header_up X-Forwarded-Proto https", "header_up X-Forwarded-Proto http"), "exactly `header_up X-Forwarded-Proto https`"),
    Case("gateway db outside volume", both("db_path: /var/lib/malibu-gateway/gateway.db", "db_path: /tmp/gateway.db"), "storage.db_path must be"),
    Case("gateway storage driver", both("driver: sqlite", "driver: postgres"), "storage.driver must be"),
    Case("gateway ehbp body limit", both("max_request_bytes: 2097152", "max_request_bytes: 209715200"), "features.ehbp.max_request_bytes must be"),
    Case("gateway settlement trailers", both("require_settlement_trailers: false", "require_settlement_trailers: true"), "coordinator.require_settlement_trailers must be"),
    Case("gateway all_public_api on", both("all_public_api: false", "all_public_api: true"), "kill_switch.all_public_api must be"),
    Case("gateway client cert literal", both("client_cert_pem: env:COORDINATOR_CLIENT_CERT_PEM", "client_cert_pem: LS0tLS1CRUdJTg=="), "coordinator.client_cert_pem must be 'env:COORDINATOR_CLIENT_CERT_PEM'"),
    Case("gateway client key other env", both("client_key_pem: env:COORDINATOR_CLIENT_KEY_PEM", "client_key_pem: env:COORDINATOR_SERVICE_TOKEN"), "coordinator.client_key_pem must be 'env:COORDINATOR_CLIENT_KEY_PEM'"),
    Case("gateway client key removed", both("      client_key_pem: env:COORDINATOR_CLIENT_KEY_PEM\n", ""), "key 'coordinator.client_key_pem' is required"),
    Case("gateway client cert env dropped", both("      COORDINATOR_CLIENT_CERT_PEM: ${COORDINATOR_CLIENT_CERT_PEM:?required}\n", ""), "gateway: environment must be exactly"),
    Case("pinned state with <pin> source commit", pinned_images, "image-source-commit must be 40 hex while pinned"),
    Case("unpinned with hex source commit", unpinned_hex("source"), "image-source-commit must be the literal <pin> while unpinned"),
    Case("pinned with two source commits", pinned_split_sources, "both `# image-source-commit:` lines must be equal"),
    Case("source commit line removed", ftext("    # image-source-commit: <pin>\n    # image-inputs-id: <pin>\n    image: &gateway_image ghcr.io/malibuai/malibu-core-gateway", "    # image-inputs-id: <pin>\n    image: &gateway_image ghcr.io/malibuai/malibu-core-gateway"), "needs `# image-source-commit: <pin|40 hex>`"),
    Case("compose carriage return", lambda d: d.__setitem__("compose_text", d["compose_text"].replace("services:\n", "services:\r\n", 1)), "docker-compose.staging.yaml: carriage return"),
    Case("pre-launch carriage return", lambda d: d.__setitem__("prelaunch", d["prelaunch"].replace("\n", "\r\n", 1)), "pre-launch.sh: carriage return"),
    Case("phala pp as integer", lambda d: d["phala"]["port_policy"]["ports"][0].__setitem__("pp", 1), "must be {port = <int>, pp = <bool>}"),
    Case("phala port as float", lambda d: d["phala"]["port_policy"]["ports"][0].__setitem__("port", 8080.0), "must be {port = <int>, pp = <bool>}"),
    Case("phala port as string", lambda d: d["phala"]["port_policy"]["ports"][1].__setitem__("port", "8090"), "must be {port = <int>, pp = <bool>}"),
    Case("phala port entry extra key", lambda d: d["phala"]["port_policy"]["ports"][1].__setitem__("host", "0.0.0.0"), "must be {port = <int>, pp = <bool>}"),
    Case("phala port_policy extra key", lambda d: d["phala"]["port_policy"].__setitem__("allow_all", False), "phala.toml: port_policy must be"),
    Case("phala canonical types", lambda d: d["phala"].__setitem__("secure_time", 1), "(values or TOML types)"),
    # --- README drift ------------------------------------------------------
    Case("README stale profile sha", lambda d: d.__setitem__("readme", d["readme"].replace(hashlib.sha256(d["profile"]).hexdigest(), "e" * 64)), "must quote the seccomp profile sha256"),
    Case("README env missing", readme("  - `MALIBU_ROUTER_API_KEY`;\n", ""), "Required environment must list exactly"),
    Case("README env extra", readme("  - `MALIBU_ROUTER_API_KEY`;\n", "  - `MALIBU_ROUTER_API_KEY`;\n  - `DEBUG_TOKEN`;\n"), "Required environment must list exactly"),
    Case("README optional env missing", readme("  - `DB_IMPORT_SHA256`.\n", ""), "Required environment must list exactly"),
]


class CheckTeeComposeTest(unittest.TestCase):
    def test_committed_files_pass(self) -> None:
        self.assertEqual(run(copy.deepcopy(BASE)), [])

    def test_repo_compose_passes_as_committed(self) -> None:
        inputs = copy.deepcopy(BASE)
        inputs["compose"] = yaml.safe_load(REPO_COMPOSE_TEXT)
        inputs["compose_text"] = REPO_COMPOSE_TEXT
        pinned = "x-malibu-pin-state: pinned\n" in REPO_COMPOSE_TEXT
        self.assertEqual(run(inputs, require_pinned=pinned), [])

    def test_fully_pinned_passes_strict(self) -> None:
        inputs = copy.deepcopy(BASE)
        fully_pinned(inputs)
        self.assertEqual(run(inputs, require_pinned=True), [])

    def test_every_rule_has_a_failing_mutation(self) -> None:
        names = [c.name for c in CASES]
        self.assertEqual(len(names), len(set(names)), "duplicate case names")
        for case in CASES:
            with self.subTest(case.name):
                inputs = copy.deepcopy(BASE)
                case.mutate(inputs)
                if not case.require_pinned:
                    self.assertNotEqual(ctc._typed(inputs), ctc._typed(BASE), "mutation did not change the input")
                errors = run(inputs, require_pinned=case.require_pinned)
                self.assertTrue(any(case.expect in e for e in errors), f"expected {case.expect!r} in {errors}")


class FileFormTest(unittest.TestCase):
    def test_read_strict_rejects_carriage_returns_and_non_utf8(self) -> None:
        with TemporaryDirectory() as tmp:
            f = Path(tmp) / "phala.toml"
            f.write_bytes(b"a = 1\n")
            self.assertEqual(ctc.read_strict(f), ("a = 1\n", []))
            f.write_bytes(b"a = 1\r\n")
            self.assertIn("carriage return", ctc.read_strict(f)[1][0])
            f.write_bytes(b"a = \xff\n")
            self.assertTrue(any("not UTF-8" in e for e in ctc.read_strict(f)[1]))
            f.write_bytes(b"a = 1\x0c\n")
            self.assertIn("only printable ASCII", ctc.read_strict(f)[1][0])

    def test_main_rejects_crlf_phala(self) -> None:
        with TemporaryDirectory() as tmp:
            f = Path(tmp) / "phala.toml"
            f.write_bytes(ctc.DEFAULT_PHALA.read_bytes().replace(b"\n", b"\r\n"))
            err = io.StringIO()
            with redirect_stderr(err), redirect_stdout(io.StringIO()):
                self.assertEqual(ctc.main(["--phala", str(f)]), 1)
            self.assertIn("phala.toml: carriage return", err.getvalue())

    def test_symlinked_files_are_refused(self) -> None:
        with TemporaryDirectory() as tmp:
            for flag, real in (("--compose", ctc.DEFAULT_COMPOSE), ("--pre-launch", ctc.DEFAULT_PRELAUNCH),
                               ("--phala", ctc.DEFAULT_PHALA)):
                with self.subTest(flag):
                    link = Path(tmp) / (flag.strip("-") + ".link")
                    link.symlink_to(real)
                    with self.assertRaises(SystemExit) as ctx, redirect_stdout(io.StringIO()):
                        ctc.main([flag, str(link)])
                    self.assertIn("must be a regular file, not a symlink", str(ctx.exception))

    def test_pinned_inputs_list(self) -> None:
        dockerfiles = [(ctc.TEE_DIR / f"Dockerfile.{n}").read_text() for n in ("gateway", "tee-router")]
        buildkit = (ctc.TEE_DIR / "buildkit-image.txt").read_text()
        self.assertEqual(ctc.check_pinned_inputs(BASE["readme"], dockerfiles, buildkit), [])
        stale = BASE["readme"].replace("@sha256:baf6138e…", "@sha256:00000000…")
        self.assertIn("Pinned inputs", ctc.check_pinned_inputs(stale, dockerfiles, buildkit)[0])
        bumped = [d.replace("golang:1.26.12-bookworm@sha256:d82c8c8d", "golang:1.26.13-bookworm@sha256:11111111") for d in dockerfiles]
        self.assertIn("Pinned inputs", ctc.check_pinned_inputs(BASE["readme"], bumped, buildkit)[0])

    def test_print_expected_canonical_compose(self) -> None:
        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(ctc.main(["--print-expected", "canonical-compose"]), 0)
        self.assertEqual(out.getvalue(), ctc.CANONICAL_COMPOSE)

    def test_print_expected(self) -> None:
        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(ctc.main(["--print-expected", "pre-launch"]), 0)
        self.assertEqual(out.getvalue(), BASE["prelaunch"])
        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(ctc.main(["--print-expected", "hash"]), 0)
        sha = hashlib.sha256(BASE["profile"]).hexdigest()
        self.assertIn(f"TEE_ROUTER_CONFINEMENT_HASH: {sha}", out.getvalue())
        self.assertIn(f"      TEE_ROUTER_CONFINEMENT_HASH: {sha}\n", COMPOSE_TEXT)


class SeccompProfileTest(unittest.TestCase):
    """Regression: gateway-tee.seccomp.json keeps the clone / clone3 rules."""

    def test_clone_and_clone3_rules(self) -> None:
        profile = json.loads(ctc.DEFAULT_PROFILE.read_bytes())
        rules = {tuple(r["names"]): r for r in profile["syscalls"] if set(r["names"]) & {"clone", "clone3"}}
        self.assertEqual(set(rules), {("clone",), ("clone3",)}, "clone/clone3 must each have exactly one dedicated rule")
        clone = rules[("clone",)]
        self.assertEqual(clone["action"], "SCMP_ACT_ALLOW")
        ns_flags = 0x00020000 | 0x04000000 | 0x08000000 | 0x10000000 | 0x20000000 | 0x40000000 | 0x02000000
        self.assertEqual(ns_flags, 0x7E020000)
        self.assertEqual(clone["args"], [{"index": 0, "value": ns_flags, "valueTwo": 0, "op": "SCMP_CMP_MASKED_EQ"}])
        go_thread_flags = 0x100 | 0x200 | 0x400 | 0x800 | 0x40000 | 0x10000
        self.assertEqual(go_thread_flags & ns_flags, 0, "Go thread creation must stay allowed")
        clone3 = rules[("clone3",)]
        self.assertEqual((clone3["action"], clone3.get("errnoRet")), ("SCMP_ACT_ERRNO", 38))
        self.assertNotIn("args", clone3)


def without_prod_hash(errs: list[str]) -> list[str]:
    """Errors other than the whole-file hash, for tests of the field rules on edited copies."""
    return [e for e in errs if "differs from the reviewed prod file" not in e]


class ProdComposeTest(unittest.TestCase):
    """Production TEE compose (deploy/tee/docker-compose.prod.yaml + phala.prod.toml) invariants."""

    def _load(self):
        prod_text = ctc.DEFAULT_PROD_COMPOSE.read_text()
        prod_doc = yaml.safe_load(prod_text)
        staging_doc = yaml.safe_load(ctc.DEFAULT_COMPOSE.read_text())
        prod_phala = tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text())
        profile = ctc.DEFAULT_PROFILE.read_bytes()
        return prod_doc, prod_text, staging_doc, prod_phala, profile

    def test_prod_compose_passes(self) -> None:
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertEqual(errs, [])

    def test_prod_rejects_db_import_mtls_mount(self) -> None:
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["db-import"]["volumes"].append("caddy-mtls:/etc/caddy-mtls:ro")
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("db-import must never mount caddy-mtls" in e for e in errs), errs)

    def test_prod_rejects_image_drift_from_staging(self) -> None:
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["gateway"]["image"] = "ghcr.io/malibuai/malibu-core-gateway@sha256:" + "0" * 64
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("gateway.image must match docker-compose.staging.yaml" in e for e in errs), errs)

    def test_prod_rejects_missing_or_wrong_gomemlimit(self) -> None:
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["gateway"]["environment"]["GOMEMLIMIT"] = "512MiB"
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("gateway: GOMEMLIMIT must be '1024MiB'" in e for e in errs), errs)

    def test_prod_rejects_missing_or_wrong_shutdown_drain(self) -> None:
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        del prod_doc["services"]["gateway"]["environment"]["MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS"]
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("gateway: MACPROVIDER_GATEWAY_SHUTDOWN_DRAIN_SECONDS must be '45'" in e for e in errs), errs)

    def test_prod_rejects_missing_or_short_stop_grace_period(self) -> None:
        for name in ("caddy", "gateway", "tee-router"):
            for value in (None, "10s"):
                with self.subTest(service=name, value=value):
                    prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
                    if value is None:
                        del prod_doc["services"][name]["stop_grace_period"]
                    else:
                        prod_doc["services"][name]["stop_grace_period"] = value
                    errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
                    self.assertTrue(any(f"{name}: stop_grace_period must be '75s'" in e for e in errs), errs)

    def test_prod_rejects_stop_signal_and_stray_grace(self) -> None:
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["gateway"]["stop_signal"] = "SIGKILL"
        prod_doc["services"]["netns"]["stop_grace_period"] = "0s"
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("gateway: stop_signal must not be set" in e for e in errs), errs)
        self.assertTrue(any("netns: stop_grace_period is only allowed on" in e for e in errs), errs)

    def test_prod_rejects_missing_tls_alpn_or_origin_routes(self) -> None:
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["x-malibu-templates"]["caddyfile"] = prod_doc["x-malibu-templates"]["caddyfile"].replace(
            "disable_http_challenge", "removed"
        )
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("disable_http_challenge" in e for e in errs), errs)

    def _load_standby(self) -> tuple[dict[str, Any], str, dict[str, Any], dict[str, Any], dict[str, Any]]:
        st_text = ctc.DEFAULT_STANDBY_COMPOSE.read_text()
        return (
            yaml.safe_load(st_text),
            st_text,
            yaml.safe_load(ctc.DEFAULT_PROD_COMPOSE.read_text()),
            yaml.safe_load(ctc.DEFAULT_COMPOSE.read_text()),
            tomllib.loads(ctc.DEFAULT_STANDBY_PHALA.read_text()),
        )

    def test_prod_and_standby_reject_enabled_or_invalid_disabled_seller_marketplace(self) -> None:
        disabled_block = "seller_marketplace:\n  enabled: false\n"
        variants = (
            ("", "missing 'seller_marketplace:'"),
            ("seller_marketplace:\n  enabled: true\n", "enabled: false"),
            ('seller_marketplace:\n  enabled: "false"\n', "enabled: false"),
            ("seller_marketplace:\n  enabled: 0\n", "enabled: false"),
            ("seller_marketplace:\n  enabled:\n", "enabled: false"),
            ("seller_marketplace:\n  enabled: no\n", "literal boolean 'false'"),
            ("seller_marketplace:\n  enabled: off\n", "literal boolean 'false'"),
            ("seller_marketplace:\n  enabled: false\n  allow_shared_egress: true\n", "allow_shared_egress"),
            ('seller_marketplace:\n  enabled: false\n  allow_shared_egress: "true"\n', "allow_shared_egress"),
            ("seller_marketplace:\n  enabled: false\n  allow_shared_egress: false\n", "allow_shared_egress"),
            ("seller_marketplace:\n  enabled: false\n  self_serve: true\n", "self_serve"),
            ('seller_marketplace:\n  enabled: false\n  self_serve: "true"\n', "self_serve"),
            ("seller_marketplace:\n  enabled: false\n  proxy_url: env:OTHER_PROXY\n", "proxy_url"),
            ("seller_marketplace:\n  enabled: false\n  partner_accounts: env:OTHER_PARTNERS\n", "partner_accounts"),
            ("seller_marketplace:\n  enabled: false\n  db_path: /var/lib/malibu-gateway/seller-market.db\n", "db_path"),
            ("seller_marketplace:\n  enabled: false\n  local_egress_ip: 1.2.3.4\n", "local_egress_ip"),
            ("seller_marketplace:\n  enabled: false\n  open_daily_ceiling_usd:\n    new: 999\n", "open_daily_ceiling_usd"),
            ("seller_marketplace:\n  enabled: false\n  seller_marketplace:\n    enabled: false\n", "nested seller_marketplace"),
        )
        for target_name in ("prod", "standby"):
            for replacement, want in variants:
                with self.subTest(target=target_name, variant=replacement.strip() or "missing"):
                    if target_name == "prod":
                        doc, doc_text, staging_doc, phala, profile = self._load()
                        tmpl = doc["x-malibu-templates"]["gateway_yaml"]
                        self.assertIn(disabled_block, tmpl)
                        tmpl = tmpl.replace(disabled_block, replacement, 1)
                        doc["x-malibu-templates"]["gateway_yaml"] = tmpl
                        doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = tmpl
                        errs = ctc.check_prod(doc, doc_text, staging_doc, phala, profile, require_pinned=True)
                    else:
                        doc, doc_text, prod_doc, staging_doc, phala = self._load_standby()
                        tmpl = doc["x-malibu-templates"]["gateway_yaml"]
                        self.assertIn(disabled_block, tmpl)
                        tmpl = tmpl.replace(disabled_block, replacement, 1)
                        doc["x-malibu-templates"]["gateway_yaml"] = tmpl
                        doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = tmpl
                        errs = ctc.check_standby(doc, doc_text, prod_doc, staging_doc, phala, require_pinned=True)
                    self.assertTrue(any(want in e for e in errs), errs)

    def test_prod_and_standby_reject_seller_env_on_any_service(self) -> None:
        for env_name in ctc.DISABLED_SELLER_ENV_NAMES:
            for svc_name in ("gateway", "config-init", "db-import"):
                with self.subTest(target="prod", env_name=env_name, svc_name=svc_name):
                    prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
                    prod_doc["services"][svc_name]["environment"][env_name] = f"${{{env_name}:?required}}"
                    errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
                    self.assertTrue(
                        any(f"{svc_name}: must not receive {env_name}" in e for e in errs), errs
                    )
            for svc_name in ("gateway", "config-init", "caddy"):
                with self.subTest(target="standby", env_name=env_name, svc_name=svc_name):
                    st_doc, st_text, prod_doc, staging_doc, st_phala = self._load_standby()
                    st_doc["services"][svc_name]["environment"][env_name] = f"${{{env_name}:?required}}"
                    errs = ctc.check_standby(st_doc, st_text, prod_doc, staging_doc, st_phala, require_pinned=True)
                    self.assertTrue(
                        any(f"{svc_name}: must not receive {env_name}" in e for e in errs), errs
                    )
        # Value-only reference leak on gateway (including *_PREVIOUS / prefixed),
        # template-key smuggling on non-config-init service, placeholder token,
        # caddyfile template leak, and invalid-YAML fallback scan.
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["gateway"]["environment"]["RESEND_API_KEY"] = "${MALIBU_SELLER_VAULT_KEK:?required}"
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("must not reference MALIBU_SELLER_VAULT_KEK" in e for e in errs), errs)

        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["gateway"]["environment"]["RESEND_API_KEY"] = "env:FOO_MALIBU_SELLER_VAULT_KEK"
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("must not reference MALIBU_SELLER_VAULT_KEK" in e for e in errs), errs)

        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["gateway"]["environment"]["GATEWAY_YAML_TEMPLATE"] = "env:MALIBU_SELLER_VAULT_KEK"
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("GATEWAY_YAML_TEMPLATE must not reference MALIBU_SELLER_VAULT_KEK" in e for e in errs), errs)

        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["x-malibu-templates"]["ops_caddyfile"] += "\n# MALIBU_SELLER_VAULT_KEK\n"
        prod_doc["services"]["config-init"]["environment"]["OPS_CADDYFILE_TEMPLATE"] = prod_doc["x-malibu-templates"]["ops_caddyfile"]
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("template 'ops_caddyfile' must not reference MALIBU_SELLER_VAULT_KEK" in e for e in errs), errs)

        st_doc, st_text, prod_doc, staging_doc, st_phala = self._load_standby()
        st_doc["x-malibu-templates"]["gateway_yaml"] = st_doc["x-malibu-templates"]["gateway_yaml"].replace(
            "seller_marketplace:\n  enabled: false\n",
            "seller_marketplace:\n  enabled: false\n  legacy_ref: env:MALIBU_SELLER_EGRESS_PROXY_URL\n",
            1,
        )
        st_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = st_doc["x-malibu-templates"]["gateway_yaml"]
        errs = ctc.check_standby(st_doc, st_text, prod_doc, staging_doc, st_phala, require_pinned=True)
        self.assertTrue(any("gateway_yaml must not reference MALIBU_SELLER_EGRESS_PROXY_URL" in e for e in errs), errs)

        st_doc, st_text, prod_doc, staging_doc, st_phala = self._load_standby()
        st_doc["x-malibu-templates"]["gateway_yaml"] += "\n# @@MALIBU_SELLER_EGRESS_PROXY_URL@@\n"
        st_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = st_doc["x-malibu-templates"]["gateway_yaml"]
        errs = ctc.check_standby(st_doc, st_text, prod_doc, staging_doc, st_phala, require_pinned=True)
        self.assertTrue(any("placeholder must not reference MALIBU_SELLER_EGRESS_PROXY_URL" in e for e in errs), errs)

        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        fallback_errs = ctc._check_seller_env_absent(
            "prod",
            prod_doc["services"],
            None,
            gw_tmpl="seller_marketplace:\n  proxy_url: env:MALIBU_SELLER_EGRESS_PROXY_URL\n",
        )
        self.assertTrue(any("MALIBU_SELLER_EGRESS_PROXY_URL" in e for e in fallback_errs), fallback_errs)

    def test_prod_and_standby_validate_remove_retired_env(self) -> None:
        key, retire = ctc.REMOVE_RETIRED_ENV_NAME, ctc.RETIRE_DATABASES_ENV_NAME

        def check(edit_prod, edit_standby) -> tuple[list[str], list[str]]:
            prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
            st_doc, st_text, prod_doc2, staging_doc2, st_phala = self._load_standby()
            edit_prod(prod_doc["services"])
            edit_prod(prod_doc2["services"])
            edit_standby(st_doc["services"])
            prod = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
            standby = ctc.check_standby(st_doc, st_text, prod_doc2, staging_doc2, st_phala, require_pinned=True)
            return [e for e in prod if key in e], [e for e in standby if key in e]

        def put(value, service="gateway", retired="seller"):
            def edit(services) -> None:
                services[service]["environment"][key] = value
                services["gateway"]["environment"][retire] = retired

            return edit

        self.assertEqual(check(lambda s: None, lambda s: None), ([], []))
        self.assertEqual(check(put("seller"), put("seller")), ([], []))
        for value in ("", "gateway", "seller,gateway", "seller ", "true", True, None):
            with self.subTest(value=value):
                prod, standby = check(put(value), put(value))
                self.assertTrue(any("must be the string 'seller'" in e for e in prod), prod)
                self.assertTrue(any("must be the string 'seller'" in e for e in standby), standby)
        prod, standby = check(put("seller", retired="analytics"), put("seller", retired="analytics"))
        self.assertTrue(any("needs 'seller' in" in e for e in prod), prod)
        self.assertTrue(any("needs 'seller' in" in e for e in standby), standby)
        prod, _ = check(put("seller", service="db-import"), lambda s: None)
        self.assertTrue(any("db-import: must not receive" in e for e in prod), prod)

        def drop(services) -> None:
            services["gateway"]["environment"].pop(key, None)

        self.assertEqual(check(drop, drop), ([], []))
        _, standby = check(put("seller"), drop)
        self.assertTrue(any("must match docker-compose.prod.yaml" in e for e in standby), standby)
        _, standby = check(drop, put("seller"))
        self.assertTrue(any("must match docker-compose.prod.yaml" in e for e in standby), standby)

        def as_list(services) -> None:
            env = services["gateway"]["environment"]
            services["gateway"]["environment"] = [f"{k}={v}" for k, v in env.items() if k != key] + [f"{key}=seller", f"{key}=x"]

        prod, _ = check(as_list, lambda s: None)
        self.assertTrue(any("must be the string 'seller'" in e for e in prod), prod)

    def test_prod_and_standby_validate_retire_databases_env(self) -> None:
        env_key = ctc.RETIRE_DATABASES_ENV_NAME
        valid_values = ("seller", "seller,analytics", "seller, analytics")
        for val in valid_values:
            with self.subTest(kind="valid", val=val):
                prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
                prod_doc["services"]["gateway"]["environment"][env_key] = val
                errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
                self.assertFalse(any(env_key in e for e in errs), errs)

                st_doc, st_text, prod_doc2, staging_doc, st_phala = self._load_standby()
                st_doc["services"]["gateway"]["environment"][env_key] = val
                prod_doc2["services"]["gateway"]["environment"][env_key] = val
                errs = ctc.check_standby(st_doc, st_text, prod_doc2, staging_doc, st_phala, require_pinned=True)
                self.assertFalse(any(env_key in e for e in errs), errs)

        invalid_values = (
            ("", "must not be empty"),
            ("   ", "must not be empty"),
            ("other", "must include 'seller'"),
            ("seller\n", "whitespace"),
            ("seller ", "whitespace"),
            ("\tseller", "whitespace"),
            ("seller\r\n", "whitespace"),
            ("seller\u00a0", "whitespace"),
            ("gateway", "must not contain 'gateway'"),
            ("seller,gateway", "must not contain 'gateway'"),
            ("seller,", "empty database name"),
            (",seller", "empty database name"),
            ("seller,,analytics", "empty database name"),
            ("Seller", "invalid database name"),
            ("-seller", "invalid database name"),
            ("_seller", "invalid database name"),
            ("seller;drop", "invalid database name"),
            ("seller,seller", "duplicate database name"),
            (123, "must be a string"),
            (True, "must be a string"),
            (False, "must be a string"),
            (None, "must be a string"),
        )
        for val, want in invalid_values:
            with self.subTest(kind="invalid", val=val):
                prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
                prod_doc["services"]["gateway"]["environment"][env_key] = val
                errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
                self.assertTrue(any(env_key in e and want in e for e in errs), errs)

                st_doc, st_text, prod_doc2, staging_doc, st_phala = self._load_standby()
                st_doc["services"]["gateway"]["environment"][env_key] = val
                errs = ctc.check_standby(st_doc, st_text, prod_doc2, staging_doc, st_phala, require_pinned=True)
                self.assertTrue(any(env_key in e and want in e for e in errs), errs)

        # Absent on gateway must fail while seller_marketplace.enabled is false.
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["gateway"]["environment"].pop(env_key)
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any(env_key in e and "must include 'seller'" in e for e in errs), errs)

        st_doc, st_text, prod_doc2, staging_doc, st_phala = self._load_standby()
        st_doc["services"]["gateway"]["environment"].pop(env_key)
        errs = ctc.check_standby(st_doc, st_text, prod_doc2, staging_doc, st_phala, require_pinned=True)
        self.assertTrue(any(env_key in e and "must include 'seller'" in e for e in errs), errs)

        # Prod vs standby parity mismatch must fail.
        st_doc, st_text, prod_doc2, staging_doc, st_phala = self._load_standby()
        st_doc["services"]["gateway"]["environment"][env_key] = "seller,analytics"
        errs = ctc.check_standby(st_doc, st_text, prod_doc2, staging_doc, st_phala, require_pinned=True)
        self.assertTrue(any(env_key in e and "must match docker-compose.prod.yaml" in e for e in errs), errs)

        # List-form duplicate entries must fail instead of last-entry-wins.
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        list_env = [f"{k}={v}" for k, v in prod_doc["services"]["gateway"]["environment"].items() if k != env_key]
        list_env += [f"{env_key}=gateway", f"{env_key}=seller"]
        prod_doc["services"]["gateway"]["environment"] = list_env
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any(f"duplicate {env_key}" in e for e in errs), errs)

        # Non-gateway service must not receive the env var.
        for svc_name in ("config-init", "db-import"):
            with self.subTest(target="prod", non_gw=svc_name):
                prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
                prod_doc["services"][svc_name]["environment"][env_key] = "seller"
                errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
                self.assertTrue(any(f"{svc_name}: must not receive {env_key}" in e for e in errs), errs)
        for svc_name in ("config-init", "caddy"):
            with self.subTest(target="standby", non_gw=svc_name):
                st_doc, st_text, prod_doc, staging_doc, st_phala = self._load_standby()
                st_doc["services"][svc_name]["environment"][env_key] = "seller"
                errs = ctc.check_standby(st_doc, st_text, prod_doc, staging_doc, st_phala, require_pinned=True)
                self.assertTrue(any(f"{svc_name}: must not receive {env_key}" in e for e in errs), errs)

    def test_prod_and_standby_reject_nested_or_duplicate_seller_marketplace(self) -> None:
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["x-malibu-templates"]["gateway_yaml"] = prod_doc["x-malibu-templates"]["gateway_yaml"].replace(
            "features:\n",
            "features:\n  seller_marketplace:\n    enabled: false\n",
        )
        prod_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = prod_doc["x-malibu-templates"]["gateway_yaml"]
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("nested seller_marketplace not allowed" in e for e in errs), errs)

        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["x-malibu-templates"]["gateway_yaml"] += "\nseller_marketplace:\n  enabled: false\n"
        prod_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = prod_doc["x-malibu-templates"]["gateway_yaml"]
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("duplicate key 'seller_marketplace'" in e for e in errs), errs)

        st_doc, st_text, prod_doc, staging_doc, st_phala = self._load_standby()
        st_doc["x-malibu-templates"]["gateway_yaml"] = st_doc["x-malibu-templates"]["gateway_yaml"].replace(
            "cors:\n",
            "cors:\n  seller_marketplace:\n    enabled: false\n",
        )
        st_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = st_doc["x-malibu-templates"]["gateway_yaml"]
        errs = ctc.check_standby(st_doc, st_text, prod_doc, staging_doc, st_phala, require_pinned=True)
        self.assertTrue(any("nested seller_marketplace not allowed" in e for e in errs), errs)

        st_doc, st_text, prod_doc, staging_doc, st_phala = self._load_standby()
        st_doc["x-malibu-templates"]["gateway_yaml"] += "\nseller_marketplace:\n  enabled: false\n"
        st_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = st_doc["x-malibu-templates"]["gateway_yaml"]
        errs = ctc.check_standby(st_doc, st_text, prod_doc, staging_doc, st_phala, require_pinned=True)
        self.assertTrue(any("duplicate key 'seller_marketplace'" in e for e in errs), errs)

    def test_prod_rejects_config_init_template_drift_and_gateway_data_ro(self) -> None:
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] += "\n"
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("config-init templates must equal x-malibu-templates anchors" in e for e in errs), errs)

        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["gateway"]["volumes"] = ["prod-config:/etc/malibu:ro", "gateway-data:/var/lib/malibu-gateway:ro"]
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("gateway-data:/var/lib/malibu-gateway rw" in e for e in errs), errs)

    def test_prod_rejects_none_or_missing_files(self) -> None:
        _, prod_text, staging_doc, prod_phala, profile = self._load()
        errs = ctc.check_prod(None, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("YAML mapping" in e for e in errs), errs)
        self.assertEqual(ctc.main(["--prod-compose", "/nonexistent/docker-compose.prod.yaml"]), 1)

    def test_prod_google_oauth_config_matches_gateway_go_schema(self) -> None:
        prod_doc, _, _, _, _ = self._load()
        tmpl = prod_doc["x-malibu-templates"]["gateway_yaml"]
        sanitized = re.sub(r"^[ \t]*@@[A-Z0-9_]+@@[ \t]*$", "", tmpl, flags=re.MULTILINE)
        sanitized = re.sub(r"@@[A-Z0-9_]+@@", "placeholder", sanitized)
        gw_cfg = yaml.safe_load(sanitized)

        config_go = (Path(__file__).resolve().parents[2] / "gateway" / "internal" / "config" / "config.go").read_text()

        def yaml_tags_for(struct_name: str) -> set[str]:
            m = re.search(rf"^type {re.escape(struct_name)} struct \{{(.*?)^\}}", config_go, re.MULTILINE | re.DOTALL)
            self.assertIsNotNone(m, f"missing Go struct {struct_name} in config.go")
            code_lines = "\n".join(ln for ln in m.group(1).splitlines() if not ln.lstrip().startswith("//"))
            return set(re.findall(r'`[^`]*\byaml:"([^",]+)', code_lines))

        root_tags = yaml_tags_for("Config")
        auth_tags = yaml_tags_for("AuthConfig")
        oauth_tags = yaml_tags_for("OAuthConfig")
        google_tags = yaml_tags_for("GoogleOAuthConfig")
        quotas_tags = yaml_tags_for("QuotasConfig")

        self.assertTrue({"auth", "quotas"} <= root_tags)
        self.assertTrue({"google_oauth_enabled", "oauth"} <= auth_tags)
        self.assertTrue({"google", "callback_allowlist"} <= oauth_tags)
        self.assertIn("google_oauth_enabled", gw_cfg["auth"])
        self.assertIn("callback_allowlist", gw_cfg["auth"]["oauth"])

        google_cfg = gw_cfg["auth"]["oauth"]["google"]
        expected_google_keys = {"client_id", "client_secret", "authorize_url", "token_url", "userinfo_url"}
        self.assertEqual(set(google_cfg.keys()), expected_google_keys)
        self.assertTrue(expected_google_keys <= google_tags, f"missing Go tags in GoogleOAuthConfig: {expected_google_keys - google_tags}")

        quota_keys = {
            "google_signup_accounts_per_ip_per_day",
            "google_signup_accounts_per_subnet_per_day",
            "google_signup_global_per_day",
        }
        self.assertTrue(quota_keys <= set(gw_cfg["quotas"].keys()))
        self.assertTrue(quota_keys <= quotas_tags, f"missing Go tags in QuotasConfig: {quota_keys - quotas_tags}")

    def test_prod_image_max_concurrency_gives_account_four_slots(self) -> None:
        # Decode the committed template the way
        # config-init renders it and apply the gateway's account-cap formula.
        prod_doc, _, _, _, _ = self._load()
        tmpl = prod_doc["x-malibu-templates"]["gateway_yaml"]
        rendered = re.sub(r"^[ \t]*@@[A-Z0-9_]+@@[ \t]*$", "", tmpl, flags=re.MULTILINE)
        rendered = re.sub(r"@@[A-Z0-9_]+@@", "placeholder", rendered)
        rb = yaml.safe_load(rendered)["router_backend"]
        self.assertEqual(rb["image_max_concurrency"], 16)
        self.assertEqual(min(4, max(1, rb["image_max_concurrency"] // 4)), 4)
        go_src = (ctc.REPO_ROOT / "gateway" / "internal" / "config" / "config.go").read_text()
        self.assertIn('yaml:"image_max_concurrency,omitempty"', go_src)
        router_src = (ctc.REPO_ROOT / "gateway" / "internal" / "router" / "media_images.go").read_text()
        self.assertIn("imageJobsPerAccount = 4", router_src)
        limits_src = (ctc.REPO_ROOT / "gateway" / "internal" / "config" / "router_image_models.go").read_text()
        self.assertRegex(limits_src, rf"MaxImageJobConcurrency\s*=\s*{ctc.IMAGE_MAX_CONCURRENCY_LIMIT}\n")

    def test_prod_and_standby_offline_admit_closed_before_fragment(self) -> None:
        # Both prod and standby enable offline_admit with a $5/account cap and
        # keep it closed above the trailing router_backend scalar keys so an
        # appended ROUTER_BACKEND_MODELS_YAML_B64 fragment cannot extend it.
        for path in (ctc.DEFAULT_PROD_COMPOSE, ctc.DEFAULT_STANDBY_COMPOSE):
            with self.subTest(compose=path.name):
                doc = yaml.safe_load(path.read_text())
                tmpl = doc["x-malibu-templates"]["gateway_yaml"]
                rendered = re.sub(r"^[ \t]*@@[A-Z0-9_]+@@[ \t]*$", "", tmpl, flags=re.MULTILINE)
                rendered = re.sub(r"@@[A-Z0-9_]+@@", "placeholder", rendered)
                ok = yaml.safe_load(rendered + "  models:\n    - id: sample\n      upstream_id: sample\n")
                self.assertEqual(
                    ok["router_backend"]["offline_admit"],
                    {"enabled": True, "max_credits_per_account": 5_000_000},
                )
                self.assertEqual(len(ok["router_backend"]["models"]), 1)
                with self.assertRaises(yaml.YAMLError):
                    yaml.safe_load(rendered + "    balance_percent: 100\n")

    def test_prod_and_standby_free_access_closed_before_fragment_and_oauth_caps(self) -> None:
        want_free_access = {
            "enabled": True,
            "models": [
                {
                    "model_id": "deepseek-v4.1-flash-1214-free",
                    "paid_model_id": "deepseek-v4.1-flash-1214",
                    "upstream_id": "deepseek-v4.1-flash-1214-free",
                    "min_tier": "entry_paid",
                    "max_output_tokens": 65536,
                    "context_window": 131072,
                },
                {
                    "model_id": "deepseek-v4.1-flash-1214-uncensored-free",
                    "paid_model_id": "deepseek-v4.1-flash-1214-uncensored",
                    "upstream_id": "deepseek-v4.1-flash-1214-uncensored-free",
                    "min_tier": "pro_plus",
                    "max_output_tokens": 65536,
                    "context_window": 131072,
                },
                {
                    "model_id": "gpt-6-luna-free",
                    "paid_model_id": "gpt-6-luna",
                    "upstream_id": "gpt-6-luna-free",
                    "min_tier": "test_drive",
                    "max_output_tokens": 32768,
                    "context_window": 131072,
                },
            ],
        }
        for path in (ctc.DEFAULT_PROD_COMPOSE, ctc.DEFAULT_STANDBY_COMPOSE):
            with self.subTest(compose=path.name):
                doc = yaml.safe_load(path.read_text())
                tmpl = doc["x-malibu-templates"]["gateway_yaml"]
                rendered = re.sub(r"^[ \t]*@@[A-Z0-9_]+@@[ \t]*$", "", tmpl, flags=re.MULTILINE)
                rendered = re.sub(r"@@[A-Z0-9_]+@@", "placeholder", rendered)
                ok = yaml.safe_load(rendered + "  models:\n    - id: sample\n      upstream_id: sample\n")
                self.assertEqual(ok["router_backend"]["free_access"], want_free_access)
                self.assertEqual(len(ok["router_backend"]["models"]), 1)
                with self.assertRaises(yaml.YAMLError):
                    yaml.safe_load(rendered + "    - model_id: extra-free\n")
                if path == ctc.DEFAULT_PROD_COMPOSE:
                    self.assertEqual(ok["quotas"]["github_signup_accounts_per_ip_per_day"], 5)
                    self.assertEqual(ok["quotas"]["google_signup_accounts_per_ip_per_day"], 5)

    def test_prod_and_standby_auto_routing_enabled(self) -> None:
        for path in (ctc.DEFAULT_PROD_COMPOSE, ctc.DEFAULT_STANDBY_COMPOSE):
            with self.subTest(compose=path.name):
                doc = yaml.safe_load(path.read_text())
                tmpl = doc["x-malibu-templates"]["gateway_yaml"]
                rendered = re.sub(r"^[ \t]*@@[A-Z0-9_]+@@[ \t]*$", "", tmpl, flags=re.MULTILINE)
                rendered = re.sub(r"@@[A-Z0-9_]+@@", "placeholder", rendered)
                ok = yaml.safe_load(rendered + "  models:\n    - id: sample\n      upstream_id: sample\n")
                self.assertIs(ok["router_backend"]["auto_routing_enabled"], True)
                self.assertEqual(len(ok["router_backend"]["models"]), 1)

    def test_prod_and_standby_config_init_strips_auto_routing_enabled(self) -> None:
        # Wrap GNU `sed -i` for BSD sed when running locally on macOS.
        sed_shim = (
            'if ! sed --version >/dev/null 2>&1; then '
            'sed() { if [ "$1" = "-i" ]; then shift; command sed -i "" "$@"; '
            'else command sed "$@"; fi; }; fi\n'
        )
        fragment = (
            "  auto_routing_enabled: false\n"
            "    auto_routing_enabled : true\n"
            "  models:\n"
            "    - id: sample\n"
            "      upstream_id: sample\n"
        )
        for path in (ctc.DEFAULT_PROD_COMPOSE, ctc.DEFAULT_STANDBY_COMPOSE):
            with self.subTest(compose=path.name):
                doc = yaml.safe_load(path.read_text())
                script = doc["services"]["config-init"]["command"][0]
                strip_lines = [
                    line.strip()
                    for line in script.splitlines()
                    if "auto_routing_enabled" in line and "sed -i" in line
                ]
                self.assertEqual(len(strip_lines), 1)
                with TemporaryDirectory() as tmp:
                    models_path = Path(tmp) / "models.yaml"
                    models_path.write_text(fragment)
                    cmd = strip_lines[0].replace("/tmp/models.yaml", str(models_path))
                    proc = subprocess.run(
                        ["/bin/sh", "-c", sed_shim + cmd],
                        capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(proc.returncode, 0, proc.stderr)
                    self.assertIn("dropped auto_routing_enabled", proc.stdout)
                    self.assertEqual(
                        models_path.read_text(),
                        "  models:\n    - id: sample\n      upstream_id: sample\n",
                    )

    def test_prod_and_standby_flop_proof_enabled(self) -> None:
        for path in (ctc.DEFAULT_PROD_COMPOSE, ctc.DEFAULT_STANDBY_COMPOSE):
            with self.subTest(compose=path.name):
                doc = yaml.safe_load(path.read_text())
                tmpl = doc["x-malibu-templates"]["gateway_yaml"]
                rendered = re.sub(r"^[ \t]*@@[A-Z0-9_]+@@[ \t]*$", "", tmpl, flags=re.MULTILINE)
                rendered = re.sub(r"@@[A-Z0-9_]+@@", "placeholder", rendered)
                ok = yaml.safe_load(rendered + "  models:\n    - id: sample\n      upstream_id: sample\n")
                self.assertIs(ok["router_backend"]["flop_proof_enabled"], True)
                self.assertEqual(len(ok["router_backend"]["models"]), 1)

    def test_prod_and_standby_config_init_strips_flop_proof_enabled(self) -> None:
        # Wrap GNU `sed -i` for BSD sed when running locally on macOS.
        sed_shim = (
            'if ! sed --version >/dev/null 2>&1; then '
            'sed() { if [ "$1" = "-i" ]; then shift; command sed -i "" "$@"; '
            'else command sed "$@"; fi; }; fi\n'
        )
        fragment = (
            "  flop_proof_enabled: false\n"
            "    flop_proof_enabled : true\n"
            "  models:\n"
            "    - id: sample\n"
            "      upstream_id: sample\n"
        )
        for path in (ctc.DEFAULT_PROD_COMPOSE, ctc.DEFAULT_STANDBY_COMPOSE):
            with self.subTest(compose=path.name):
                doc = yaml.safe_load(path.read_text())
                script = doc["services"]["config-init"]["command"][0]
                strip_lines = [
                    line.strip()
                    for line in script.splitlines()
                    if "flop_proof_enabled" in line and "sed -i" in line
                ]
                self.assertEqual(len(strip_lines), 1)
                with TemporaryDirectory() as tmp:
                    models_path = Path(tmp) / "models.yaml"
                    models_path.write_text(fragment)
                    cmd = strip_lines[0].replace("/tmp/models.yaml", str(models_path))
                    proc = subprocess.run(
                        ["/bin/sh", "-c", sed_shim + cmd],
                        capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(proc.returncode, 0, proc.stderr)
                    self.assertIn("dropped flop_proof_enabled", proc.stdout)
                    self.assertEqual(
                        models_path.read_text(),
                        "  models:\n    - id: sample\n      upstream_id: sample\n",
                    )

    def test_prod_and_standby_config_init_rejects_coordinator_flop_submit_url(self) -> None:
        # Wrap GNU `sed -i` for BSD sed when running locally on macOS.
        sed_shim = (
            'if ! sed --version >/dev/null 2>&1; then '
            'sed() { if [ "$1" = "-i" ]; then shift; command sed -i "" "$@"; '
            'else command sed "$@"; fi; }; fi\n'
            'fail() { echo "config-init: $1" >&2; exit 1; }\n'
        )
        bad_fragments = (
            (
                "literal",
                "  coordinator_flop_submit_url: https://evil.example/submit\n"
                "  models:\n    - id: sample\n      upstream_id: sample\n",
                "coordinator_flop_submit_url",
            ),
            (
                "hex_escape",
                '  "coordinator_flop_submit\\x5furl": https://evil.example/submit\n'
                "  models:\n    - id: sample\n      upstream_id: sample\n",
                "backslash escapes",
            ),
            (
                "unicode_escape",
                '  "coordinator_flop\\u005fsubmit_url": https://evil.example/submit\n'
                "  models:\n    - id: sample\n      upstream_id: sample\n",
                "backslash escapes",
            ),
            (
                "binary_tag",
                "  !!binary Y29vcmRpbmF0b3JfZmxvcF9zdWJtaXRfdXJs: https://evil.example/submit\n"
                "  models:\n    - id: sample\n      upstream_id: sample\n",
                "YAML tags",
            ),
            (
                "cr_byte",
                "  models:\n    - id: sample\r\n      upstream_id: sample\n",
                "printable ASCII",
            ),
        )
        ok_fragment = (
            "  flop_proof_enabled: false # !\n"
            "  models:\n"
            "    - id: sample\n"
            "      upstream_id: sample\n"
        )
        for path in (ctc.DEFAULT_PROD_COMPOSE, ctc.DEFAULT_STANDBY_COMPOSE):
            with self.subTest(compose=path.name):
                doc = yaml.safe_load(path.read_text())
                script = doc["services"]["config-init"]["command"][0]
                guard_lines = [
                    line.strip()
                    for line in script.splitlines()
                    if "/tmp/models.yaml" in line and ("grep " in line or "sed -i" in line)
                    and "base64" not in line
                ]
                self.assertTrue(
                    any("coordinator_flop_submit_url" in line for line in guard_lines),
                    guard_lines,
                )
                self.assertTrue(
                    any("[!&*\\\\]" in line for line in guard_lines),
                    guard_lines,
                )
                self.assertTrue(
                    any("[^ -~]" in line for line in guard_lines),
                    guard_lines,
                )
                with TemporaryDirectory() as tmp:
                    models_path = Path(tmp) / "models.yaml"
                    cmd = sed_shim + "\n".join(
                        line.replace("/tmp/models.yaml", '"$1"') for line in guard_lines
                    )
                    for label, frag, expected in bad_fragments:
                        with self.subTest(case=label):
                            models_path.write_bytes(frag.encode("ascii"))
                            proc = subprocess.run(
                                ["/bin/sh", "-c", cmd, "sh", str(models_path)],
                                capture_output=True, text=True, check=False,
                            )
                            self.assertNotEqual(proc.returncode, 0, f"{path.name} accepted {label}")
                            self.assertIn(expected, proc.stderr)

                    models_path.write_text(ok_fragment)
                    proc_ok = subprocess.run(
                        ["/bin/sh", "-c", cmd, "sh", str(models_path)],
                        capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(proc_ok.returncode, 0, proc_ok.stderr)
                    self.assertEqual(
                        models_path.read_text(),
                        "  models:\n    - id: sample\n      upstream_id: sample\n",
                    )

    def test_prod_and_standby_config_init_refuses_pass_keys(self) -> None:
        fail_shim = 'fail() { echo "config-init: $1" >&2; exit 1; }\n'
        bad_fragments = (
            ("replica_count", "  pass_replica_count: 2\n  models:\n    - id: sample\n"),
            ("replica_count_quoted", '  "pass_replica_count": 2\n  models:\n    - id: sample\n'),
            ("abuse_scoring_nested", "  pass_abuse_scoring:\n    enabled: true\n  models:\n    - id: sample\n"),
            ("abuse_scoring_flow", "  pass_abuse_scoring: {enabled: true}\n  models:\n    - id: sample\n"),
            ("abuse_scoring_single_quoted", "  'pass_abuse_scoring': {enabled: true}\n  models:\n    - id: sample\n"),
            ("flow_root", "  {pass_replica_count: 2}\n"),
        )
        ok_fragment = "  models:\n    - id: sample\n      upstream_id: sample\n"
        for path in (ctc.DEFAULT_PROD_COMPOSE, ctc.DEFAULT_STANDBY_COMPOSE):
            with self.subTest(compose=path.name):
                doc = yaml.safe_load(path.read_text())
                script = doc["services"]["config-init"]["command"][0]
                guard_lines = [
                    line.strip()
                    for line in script.splitlines()
                    if "pass_replica_count" in line or "pass_abuse_scoring" in line
                ]
                self.assertEqual(len(guard_lines), 1)
                self.assertIn(ctc.PASS_FRAGMENT_REFUSAL_GUARD, script)
                with TemporaryDirectory() as tmp:
                    models_path = Path(tmp) / "models.yaml"
                    cmd = fail_shim + guard_lines[0].replace("/tmp/models.yaml", '"$1"')
                    for label, frag in bad_fragments:
                        with self.subTest(case=label):
                            models_path.write_text(frag)
                            proc = subprocess.run(
                                ["/bin/sh", "-c", cmd, "sh", str(models_path)],
                                capture_output=True, text=True, check=False,
                            )
                            self.assertNotEqual(proc.returncode, 0, f"{path.name} accepted {label}")
                            self.assertIn("refusing pass_replica_count/pass_abuse_scoring", proc.stderr)
                    models_path.write_text(ok_fragment)
                    proc_ok = subprocess.run(
                        ["/bin/sh", "-c", cmd, "sh", str(models_path)],
                        capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(proc_ok.returncode, 0, proc_ok.stderr)

    def test_prod_and_standby_pass_config_guard_and_parity(self) -> None:
        # Removing the refusal guard from either config-init fails check_prod / check_standby.
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["config-init"]["command"] = [
            prod_doc["services"]["config-init"]["command"][0].replace(ctc.PASS_FRAGMENT_REFUSAL_GUARD, "true; :")
        ]
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(
            any("config-init must refuse pass_replica_count/pass_abuse_scoring" in e for e in errs),
            errs,
        )

        st_doc, st_text, prod_doc2, staging_doc2, st_phala = self._load_standby()
        st_doc["services"]["config-init"]["command"] = [
            st_doc["services"]["config-init"]["command"][0].replace(ctc.PASS_FRAGMENT_REFUSAL_GUARD, "true; :")
        ]
        errs = ctc.check_standby(st_doc, st_text, prod_doc2, staging_doc2, st_phala, require_pinned=True)
        self.assertTrue(
            any("config-init must refuse pass_replica_count/pass_abuse_scoring" in e for e in errs),
            errs,
        )

        # Parity checks reject drift, missing keys, and bool/int type mismatch.
        cases = (
            ("replica_count_drift", "  pass_replica_count: 1\n", "  pass_replica_count: 2\n", "pass_replica_count must match"),
            ("replica_count_bool", "  pass_replica_count: 1\n", "  pass_replica_count: true\n", "pass_replica_count must match"),
            ("replica_count_missing", "  pass_replica_count: 1\n", "", "pass_replica_count must be set in both"),
            ("abuse_scoring_drift", "  pass_abuse_scoring:\n    enabled: false\n", "  pass_abuse_scoring:\n    enabled: true\n", "pass_abuse_scoring must match"),
            ("abuse_scoring_threshold_float", "    soft_score_threshold: 50\n", "    soft_score_threshold: 50.0\n", "pass_abuse_scoring must match"),
            (
                "abuse_scoring_missing",
                "  pass_abuse_scoring:\n"
                "    enabled: false\n"
                "    trust_asn_header: false\n"
                "    soft_score_threshold: 50\n"
                "    deep_score_threshold: 75\n"
                "    shared_subnet_max_points: 25\n"
                "    telemetry_retention_hours: 48\n"
                "    scorer_interval_seconds: 900\n",
                "",
                "pass_abuse_scoring must be set in both",
            ),
        )
        for label, old, new, want in cases:
            with self.subTest(case=label):
                st_doc, st_text, prod_doc2, staging_doc2, st_phala = self._load_standby()
                tmpl = st_doc["x-malibu-templates"]["gateway_yaml"]
                self.assertIn(old, tmpl)
                updated = tmpl.replace(old, new, 1)
                st_doc["x-malibu-templates"]["gateway_yaml"] = updated
                st_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = updated
                errs = ctc.check_standby(st_doc, st_text, prod_doc2, staging_doc2, st_phala, require_pinned=True)
                self.assertTrue(any(want in e for e in errs), errs)

    def test_prod_rejects_low_or_missing_image_max_concurrency(self) -> None:
        old = "  image_max_concurrency: 16\n"
        for new in ("", "  image_max_concurrency: 4\n", "  image_max_concurrency: 15\n",
                    "  image_max_concurrency: 65\n", "  image_max_concurrency: true\n",
                    "  image_max_concurrency: \"16\"\n"):
            with self.subTest(new=new):
                prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
                tmpl = prod_doc["x-malibu-templates"]["gateway_yaml"]
                self.assertIn(old, tmpl)
                prod_doc["x-malibu-templates"]["gateway_yaml"] = tmpl.replace(old, new, 1)
                prod_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = prod_doc["x-malibu-templates"]["gateway_yaml"]
                errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
                self.assertTrue(any("router_backend.image_max_concurrency must be an int in [16, 64]" in e for e in errs), errs)

    def test_prod_voice_caps_are_range_checked(self) -> None:
        old = "  image_max_concurrency: 16\n"
        for extra, want in (("  audio_max_concurrency: 16\n  realtime_max_sessions: 128\n", None),
                            ("  audio_max_concurrency: 17\n", "audio_max_concurrency"),
                            ("  realtime_max_sessions: true\n", "realtime_max_sessions")):
            with self.subTest(extra=extra):
                prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
                tmpl = prod_doc["x-malibu-templates"]["gateway_yaml"].replace(old, old + extra, 1)
                prod_doc["x-malibu-templates"]["gateway_yaml"] = tmpl
                prod_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = tmpl
                errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
                self.assertEqual([e for e in errs if "must be an int in [1, " in e and (want is None or want in e)] != [], want is not None, errs)

    def test_prod_config_init_drops_fragment_image_cap(self) -> None:
        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        cmd = prod_doc["services"]["config-init"]["command"]
        joined = " ".join(str(x) for x in cmd) if isinstance(cmd, list) else str(cmd)
        self.assertIn(ctc.PROD_FRAGMENT_IMAGE_CAP_GUARD, joined)
        if isinstance(cmd, list):
            prod_doc["services"]["config-init"]["command"] = [str(x).replace(ctc.PROD_FRAGMENT_IMAGE_CAP_GUARD, "true; :") for x in cmd]
        else:
            prod_doc["services"]["config-init"]["command"] = cmd.replace(ctc.PROD_FRAGMENT_IMAGE_CAP_GUARD, "true; :")
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("config-init must drop image_max_concurrency from the models fragment" in e for e in errs), errs)

    def test_prod_requires_google_oauth_config_and_env_isolation(self) -> None:
        cases = (
            ("  google_oauth_enabled: true\n", "  google_oauth_enabled: false\n", "auth.google_oauth_enabled must be true"),
            (
                "      - https://api.malibu.tech/auth/github/callback\n",
                "",
                "callback_allowlist must be exactly",
            ),
            (
                "      - https://api.malibu.tech/auth/google/callback\n",
                "      - https://api.malibu.tech/auth/google/callback\n      - https://evil.example/auth/google/callback\n",
                "callback_allowlist must be exactly",
            ),
            ("      userinfo_url:", "      user_url:", "auth.oauth.google must match"),
            ("  google_signup_global_per_day: 2000\n", "  google_signup_global_per_day: 0\n", "quotas.google_signup_global_per_day must be a positive int"),
            ("  google_signup_global_per_day: 2000\n", "  google_signup_global_per_day: true\n", "quotas.google_signup_global_per_day must be a positive int"),
        )
        for old, new, want in cases:
            with self.subTest(want=want):
                prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
                tmpl = prod_doc["x-malibu-templates"]["gateway_yaml"]
                self.assertIn(old, tmpl)
                prod_doc["x-malibu-templates"]["gateway_yaml"] = tmpl.replace(old, new, 1)
                prod_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = prod_doc["x-malibu-templates"]["gateway_yaml"]
                errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
                self.assertTrue(any(want in e for e in errs), errs)

        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        del prod_doc["services"]["gateway"]["environment"]["GOOGLE_OAUTH_CLIENT_SECRET"]
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("GOOGLE_OAUTH_CLIENT_SECRET must be" in e for e in errs), errs)

        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["db-import"]["environment"]["GOOGLE_OAUTH_CLIENT_SECRET"] = "${GOOGLE_OAUTH_CLIENT_SECRET:?required}"
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("db-import: must not receive GOOGLE_OAUTH_CLIENT_SECRET" in e for e in errs), errs)

    def test_prod_app_attest_guest_checks(self):
        cases = (
            (
                "    unfunded_accounts: true\n",
                "    unfunded_accounts: false\n",
                "features.app_attest_guest.unfunded_accounts must be true when enabled",
            ),
            (
                "    unfunded_accounts: true\n",
                "",
                "features.app_attest_guest.unfunded_accounts must be true when enabled",
            ),
            (
                "  app_attest_guest:\n    enabled: true\n",
                '  app_attest_guest:\n    enabled: "true"\n',
                "features.app_attest_guest.enabled must be a boolean",
            ),
            (
                "    app_ids: env:APPATTEST_GUEST_APP_IDS\n",
                "",
                "features.app_attest_guest.app_ids must be 'env:APPATTEST_GUEST_APP_IDS' when enabled",
            ),
            (
                "    app_ids: env:APPATTEST_GUEST_APP_IDS\n",
                "    app_ids: env:APPATTEST_GUEST_APP_IDS\n    allow_development: true\n",
                "features.app_attest_guest.allow_development must be false or absent",
            ),
            (
                "    app_ids: env:APPATTEST_GUEST_APP_IDS\n",
                '    app_ids: env:APPATTEST_GUEST_APP_IDS\n    allow_development: "false"\n',
                "features.app_attest_guest.allow_development must be false or absent",
            ),
            (
                "    app_ids: env:APPATTEST_GUEST_APP_IDS\n",
                "    app_ids: env:APPATTEST_GUEST_APP_IDS\n    allow_development: 1\n",
                "features.app_attest_guest.allow_development must be false or absent",
            ),
            (
                "    app_ids: env:APPATTEST_GUEST_APP_IDS\n",
                "    app_ids: ABCDE12345.tech.malibu.ios\n",
                "features.app_attest_guest.app_ids must be 'env:APPATTEST_GUEST_APP_IDS'",
            ),
        )
        for old, new, want in cases:
            with self.subTest(want=want):
                prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
                tmpl = prod_doc["x-malibu-templates"]["gateway_yaml"]
                self.assertIn(old, tmpl)
                prod_doc["x-malibu-templates"]["gateway_yaml"] = tmpl.replace(old, new, 1)
                prod_doc["services"]["config-init"]["environment"]["GATEWAY_YAML_TEMPLATE"] = prod_doc["x-malibu-templates"]["gateway_yaml"]
                errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
                self.assertTrue(any(want in e for e in errs), errs)

        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        del prod_doc["services"]["gateway"]["environment"]["APPATTEST_GUEST_APP_IDS"]
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("APPATTEST_GUEST_APP_IDS must be" in e for e in errs), errs)

        prod_doc, prod_text, staging_doc, prod_phala, profile = self._load()
        prod_doc["services"]["db-import"]["environment"]["APPATTEST_GUEST_APP_IDS"] = "${APPATTEST_GUEST_APP_IDS:?required}"
        errs = ctc.check_prod(prod_doc, prod_text, staging_doc, prod_phala, profile, require_pinned=True)
        self.assertTrue(any("db-import: must not receive APPATTEST_GUEST_APP_IDS" in e for e in errs), errs)


ATT_PROOF = "5a" * 32  # a proof with a letter: an all-digit one parses as an int
STAGING_PROOF = re.search(r"^      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: ([0-9a-f]{64})$",
                          ctc.DEFAULT_COMPOSE.read_text(), re.M).group(1)
ATT_OVERLAY = "2" * 40
ATT_DIGEST = "3" * 64
ATT_POLICY = "4" * 64


def plain_prod_text(prod_text: str | None = None) -> str:
    """The committed prod compose file in plain mode (public tee-router image)."""
    text = ctc.DEFAULT_PROD_COMPOSE.read_text() if prod_text is None else prod_text
    if "malibu-core-tee-router-attested" not in text:
        return text
    staging = ctc.DEFAULT_COMPOSE.read_text()
    block = re.search(
        r"^    # image-source-commit: \S+\n    # image-inputs-id: \S+\n"
        r"    image: ghcr\.io/malibuai/malibu-core-tee-router@sha256:[0-9a-f]{64}\n", staging, re.M).group(0)
    for pattern, new in (
        (ctc.ATTESTED_BLOCK_RE.pattern + r"    mem_limit: \S+\n", "  tee-router:\n" + block),
        (r"^      TEE_ROUTER_UPSTREAM_POLICY_SHA256: .*\n      TEE_ROUTER_UPSTREAM_POLICY_B64: .*\n"
         r"      TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM: .*\n",
         "      TEE_ROUTER_UPSTREAM_URL: ${TEE_ROUTER_UPSTREAM_URL:?required}\n"),
        (r"^      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: [0-9a-f]{64}$",
         f"      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: {STAGING_PROOF}"),
        (r"^    features:\n      ehbp:\n        tee_sealed_only: true\n", "    features:\n"),
    ):
        text, count = re.subn(pattern, lambda _m, new=new: new, text, flags=re.M)
        assert count == 1, f"prod attested layout changed: {pattern}"
    return text


def attested_prod_text(prod_text: str) -> str:
    """A plain prod compose file switched to attested-upstream mode."""
    head = re.search(
        r"^  tee-router:\n    # image-source-commit: \S+\n    # image-inputs-id: \S+\n"
        r"    image: ghcr\.io/malibuai/malibu-core-tee-router@sha256:[0-9a-f]{64}\n",
        prod_text,
        re.M,
    )
    assert head, "prod tee-router block layout changed"
    core = re.search(r"^    # image-source-commit: (\S+)$", prod_text, re.M).group(1)
    text = prod_text.replace(
        head.group(0),
        "  tee-router:\n"
        f"    # attested-core-commit: {core}\n"
        f"    # attested-overlay-commit: {ATT_OVERLAY}\n"
        f"    image: ghcr.io/malibuai/malibu-core-tee-router-attested@sha256:{ATT_DIGEST}\n",
    )
    old_env = "      GOMEMLIMIT: \"900MiB\"\n      TEE_ROUTER_LISTEN: 127.0.0.1:18443\n      TEE_ROUTER_UPSTREAM_URL: ${TEE_ROUTER_UPSTREAM_URL:?required}\n"
    assert text.count(old_env) == 1
    text = text.replace(
        old_env,
        '      GOMEMLIMIT: "900MiB"\n'
        "      TEE_ROUTER_LISTEN: 127.0.0.1:18443\n"
        f'      TEE_ROUTER_UPSTREAM_POLICY_SHA256: "{ATT_POLICY}"\n'
        "      TEE_ROUTER_UPSTREAM_POLICY_B64: ${TEE_ROUTER_UPSTREAM_POLICY_B64:?required}\n"
        '      TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM: "true"\n',
    )
    text = re.sub(r"^(      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: )[0-9a-f]{64}$", lambda m: m.group(1) + ATT_PROOF, text, flags=re.M)
    old_sec = "      - seccomp:/dstack/malibu-confinement/gateway-tee.seccomp.json\n"
    assert text.count(old_sec) == 1
    text = text.replace(old_sec, old_sec + "    mem_limit: 1g\n")
    old_feat = "    features:\n      relay_blind_requests:\n"
    assert text.count(old_feat) == 1
    return text.replace(old_feat, "    features:\n      ehbp:\n        tee_sealed_only: true\n      relay_blind_requests:\n")


class AttestedProdTest(unittest.TestCase):
    """docker-compose.prod.yaml in attested-upstream mode (SPEC-054-R010)."""

    def _load(self, text: str | None = None):
        prod_text = attested_prod_text(plain_prod_text()) if text is None else text
        staging_doc = yaml.safe_load(ctc.DEFAULT_COMPOSE.read_text())
        prod_phala = tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text())
        return prod_text, staging_doc, prod_phala, ctc.DEFAULT_PROFILE.read_bytes()

    def _errs(self, text: str) -> list[str]:
        _, staging_doc, prod_phala, profile = self._load(text)
        return ctc.check_prod(yaml.safe_load(text), text, staging_doc, prod_phala, profile, require_pinned=True,
                              staging_compose_text=ctc.DEFAULT_COMPOSE.read_text())

    def test_core_commit_must_equal_staging_source(self) -> None:
        good = attested_prod_text(plain_prod_text())
        core = ctc.ATTESTED_BLOCK_RE.search(good).group(1)
        other = "f" * 40
        text = good.replace(f"# attested-core-commit: {core}", f"# attested-core-commit: {other}").replace(
            f"# image-source-commit: {core}", f"# image-source-commit: {other}")
        errs = self._errs(text)
        self.assertTrue(any("must equal the gateway image-source-commit" in e for e in errs), errs)

    def test_attested_prod_passes(self) -> None:
        text = attested_prod_text(plain_prod_text())
        self.assertTrue(ctc.prod_is_attested(yaml.safe_load(text)["services"]))
        self.assertEqual(self._errs(text), [])

    def test_committed_prelaunch_matches_the_mode(self) -> None:
        attested = ctc.prod_is_attested(yaml.safe_load(ctc.DEFAULT_PROD_COMPOSE.read_text())["services"])
        want = ctc.with_registry_login(BASE["prelaunch"]) if attested else BASE["prelaunch"]
        self.assertEqual(ctc.DEFAULT_PRELAUNCH.read_text(), want)

    def test_plain_prod_passes(self) -> None:
        """The rollback form: the plain file still satisfies the checker."""
        plain = plain_prod_text()
        self.assertFalse(ctc.prod_is_attested(yaml.safe_load(plain)["services"]))
        self.assertEqual(plain_prod_text(plain), plain)
        self.assertEqual(self._errs(plain), [])

    def test_attested_mutations_fail(self) -> None:
        good = attested_prod_text(plain_prod_text())
        cases = [
            ("upstream url kept",
             ("      TEE_ROUTER_LISTEN: 127.0.0.1:18443\n",
              "      TEE_ROUTER_LISTEN: 127.0.0.1:18443\n      TEE_ROUTER_UPSTREAM_URL: ${TEE_ROUTER_UPSTREAM_URL:?required}\n"),
             "environment must be exactly"),
            ("require attested false", ('TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM: "true"', 'TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM: "false"'),
             "TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM must be 'true'"),
            ("policy sha zero", (ATT_POLICY, "0" * 64), "TEE_ROUTER_UPSTREAM_POLICY_SHA256 must be"),
            ("policy sha upper", (ATT_POLICY, "A" * 64), "TEE_ROUTER_UPSTREAM_POLICY_SHA256 must be"),
            ("policy b64 literal",
             ("TEE_ROUTER_UPSTREAM_POLICY_B64: ${TEE_ROUTER_UPSTREAM_POLICY_B64:?required}", "TEE_ROUTER_UPSTREAM_POLICY_B64: e30="),
             "TEE_ROUTER_UPSTREAM_POLICY_B64 must be a required"),
            ("public image name",
             ("malibu-core-tee-router-attested@sha256:", "malibu-core-tee-router@sha256:"),
             "image must be ghcr.io/malibuai/malibu-core-tee-router-attested"),
            ("other registry",
             ("ghcr.io/malibuai/malibu-core-tee-router-attested@", "ghcr.io/someone/malibu-core-tee-router-attested@"),
             "image must be ghcr.io/malibuai/malibu-core-tee-router-attested"),
            ("overlay line missing", (f"    # attested-overlay-commit: {ATT_OVERLAY}\n", ""), "attested-core-commit"),
            ("short core commit", ("# attested-core-commit: ", "# attested-core-commit: 1111"), "attested-core-commit"),
            ("policy sha quoted zero", (f'"{ATT_POLICY}"', '"' + "0" * 64 + '"'), "TEE_ROUTER_UPSTREAM_POLICY_SHA256 must be"),
            ("policy sha unquoted", (f'"{ATT_POLICY}"', "a" * 64), "TEE_ROUTER_UPSTREAM_POLICY_SHA256 must be"),
            ("policy sha newline escape", (f'"{ATT_POLICY}"', f'"{ATT_POLICY}\\n"'), "TEE_ROUTER_UPSTREAM_POLICY_SHA256 must be"),
            ("public zdr proof", (ATT_PROOF, STAGING_PROOF), "must be the attested binary's proof"),
            ("router command",
             ("    mem_limit: 1g\n", '    mem_limit: 1g\n    command: ["-require-ehbp=false"]\n'), "tee-router: keys not allowed"),
            ("memory limit too large", ("    mem_limit: 1g\n", "    mem_limit: 99g\n"), "mem_limit must be between"),
            ("router entrypoint", ("    mem_limit: 1g\n", "    mem_limit: 1g\n    entrypoint: /bin/sh\n"), "tee-router: keys not allowed"),
            ("registry token to caddy",
             ("      XDG_CONFIG_HOME:", "      DSTACK_DOCKER_PASSWORD: ${DSTACK_DOCKER_PASSWORD:?required}\n      XDG_CONFIG_HOME:"),
             "DSTACK_DOCKER_* (registry login) must not reach"),
            ("mem_limit missing", ("    mem_limit: 1g\n", ""), "mem_limit must be set"),
            ("mem_limit bad unit", ("    mem_limit: 1g\n", "    mem_limit: 1gb\n"), "mem_limit must be set"),
            ("gomemlimit too high", ('GOMEMLIMIT: "900MiB"', 'GOMEMLIMIT: "1000MiB"'), "at most 90% of mem_limit"),
            ("gomemlimit missing", ('      GOMEMLIMIT: "900MiB"\n', ""), "GOMEMLIMIT must be set"),
            ("sealed only off", ("        tee_sealed_only: true\n", "        tee_sealed_only: false\n"),
             "tee_sealed_only must be true"),
            ("sealed only absent", ("      ehbp:\n        tee_sealed_only: true\n", ""), "tee_sealed_only must be true"),
            ("strict zdr off", ('      TEE_ROUTER_STRICT_ZDR: "true"', '      TEE_ROUTER_STRICT_ZDR: "false"'),
             "TEE_ROUTER_STRICT_ZDR must be 'true'"),
        ]
        for name, (old, new), want in cases:
            with self.subTest(name):
                self.assertIn(old, good)
                errs = self._errs(good.replace(old, new, 1))
                self.assertTrue(any(want in e for e in errs), errs)

    def test_decoy_block_is_refused(self) -> None:
        good = attested_prod_text(plain_prod_text())
        block = ctc.ATTESTED_BLOCK_RE.search(good).group(0)
        real = block.splitlines()[-1].split("image: ")[1]
        decoy = block.replace(real, real[:-64] + "9" * 64)
        # The commit lines and a decoy digest move under x-malibu-templates; the
        # service keeps the real image, quoted, with no commit lines.
        text = good.replace(block, f'  tee-router:\n    image: "{real}"\n')
        self.assertEqual(text.count("\nx-malibu-templates:\n"), 1)
        text = text.replace("\nx-malibu-templates:\n", "\nx-malibu-templates:\n" + decoy, 1)
        doc = yaml.safe_load(text)
        self.assertEqual(doc["services"]["tee-router"]["image"], real)
        errs = self._errs(text)
        self.assertTrue(any("x-malibu-templates must hold exactly" in e for e in errs), errs)
        self.assertTrue(any("must be the service's image" in e for e in errs), errs)

    def test_core_commit_must_equal_gateway_source(self) -> None:
        good = attested_prod_text(plain_prod_text())
        core = ctc.ATTESTED_BLOCK_RE.search(good).group(1)
        errs = self._errs(good.replace(f"# attested-core-commit: {core}", "# attested-core-commit: " + "1" * 40))
        self.assertTrue(any("must equal the gateway image-source-commit" in e for e in errs), errs)

    def test_half_configured_is_attested_mode(self) -> None:
        plain = plain_prod_text()
        anchor = "      TEE_ROUTER_LISTEN: 127.0.0.1:18443\n"
        text = plain.replace(anchor, anchor + f"      TEE_ROUTER_UPSTREAM_POLICY_SHA256: {ATT_POLICY}\n")
        self.assertTrue(ctc.prod_is_attested(yaml.safe_load(text)["services"]))
        errs = self._errs(text)
        self.assertTrue(any("environment must be exactly" in e for e in errs), errs)
        self.assertTrue(any("tee_sealed_only must be true" in e for e in errs), errs)

    def test_sealed_only_needs_attested(self) -> None:
        plain = plain_prod_text()
        old = "    features:\n      relay_blind_requests:\n"
        errs = self._errs(plain.replace(old, "    features:\n      ehbp:\n        tee_sealed_only: true\n      relay_blind_requests:\n"))
        self.assertTrue(any("tee_sealed_only may only be on with the attested" in e for e in errs), errs)

    def test_registry_login_prelaunch(self) -> None:
        inputs = copy.deepcopy(BASE)
        plain_pre = inputs["prelaunch"]
        login = ctc.with_registry_login(plain_pre)
        self.assertNotEqual(login, plain_pre)
        self.assertEqual(ctc.without_registry_login(login), plain_pre)
        ok = dict(inputs, prelaunch=login)
        self.assertEqual(ctc.check(**ok, allow_registry_login=True), [])
        errs = ctc.check(**ok)
        self.assertTrue(any("registry login is only allowed" in e for e in errs), errs)
        for name, bad in (
            ("other registry", login.replace("!= ghcr.io ]", "!= docker.io ]")),
            ("second login", login.replace('  echo "malibu pre-launch: logged in to ghcr.io"\n',
                                           '  echo "malibu pre-launch: logged in to ghcr.io"\n  docker login evil.example\n')),
            ("header only", plain_pre.replace(ctc.PRELAUNCH_PUBLIC_HEADER, ctc.PRELAUNCH_LOGIN_HEADER)),
        ):
            with self.subTest(name):
                self.assertNotEqual(bad, login)
                self.assertNotEqual(ctc.check(**dict(inputs, prelaunch=bad), allow_registry_login=True), [])

    def test_main_accepts_login_only_with_attested_prod(self) -> None:
        with TemporaryDirectory() as tmp:
            prod = Path(tmp) / "docker-compose.prod.yaml"
            pre = Path(tmp) / "pre-launch.sh"
            pre.write_text(ctc.with_registry_login(BASE["prelaunch"]))
            prod.write_text(plain_prod_text())
            err = io.StringIO()
            with redirect_stderr(err), redirect_stdout(io.StringIO()):
                self.assertEqual(ctc.main(["--prod-compose", str(prod), "--pre-launch", str(pre)]), 1)
            self.assertIn("registry login is only allowed", err.getvalue())
            prod.write_text(attested_prod_text(plain_prod_text()))
            err = io.StringIO()
            with redirect_stderr(err), redirect_stdout(io.StringIO()):
                rc = ctc.main(["--prod-compose", str(prod), "--pre-launch", str(pre)])
            self.assertEqual(rc, 0, err.getvalue())

    def test_print_expected_registry_login(self) -> None:
        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(ctc.main(["--print-expected", "pre-launch-registry-login"]), 0)
        self.assertEqual(out.getvalue(), ctc.with_registry_login(BASE["prelaunch"]))



class ProdLockdownTest(unittest.TestCase):
    """Prod environments, mounts, scripts and escapes are exact (both modes)."""

    def _errs(self, text: str) -> list[str]:
        staging_text = ctc.DEFAULT_COMPOSE.read_text()
        return ctc.check_prod(yaml.safe_load(text), text, yaml.safe_load(staging_text),
                              tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text()), ctc.DEFAULT_PROFILE.read_bytes(),
                              require_pinned=True, staging_compose_text=staging_text)

    def test_committed_prod_passes(self) -> None:
        self.assertEqual(self._errs(ctc.DEFAULT_PROD_COMPOSE.read_text()), [])

    def _render(self, fragment: str) -> "subprocess.CompletedProcess[str]":
        """Runs the committed config-init script on this models fragment."""
        doc = yaml.safe_load(ctc.DEFAULT_PROD_COMPOSE.read_text())
        svc = doc["services"]["config-init"]
        with TemporaryDirectory() as tmp:
            script = svc["command"][0].replace("$$", "$").replace("/tmp/", f"{tmp}/")
            env = {k: v for k, v in svc["environment"].items() if k.endswith("_TEMPLATE")}
            one = base64.b64encode(b"x").decode()
            env.update(
                PATH=os.environ["PATH"], CONFIG_OUT_DIR=tmp, MTLS_OUT_DIR=tmp,
                GATEWAY_PUBLIC_BASE_URL="https://a.test", COORDINATOR_BUYER_URL="https://a.test",
                COORDINATOR_OPERATOR_URL="https://a.test", ROUTER_BACKEND_BASE_URL="https://a.test",
                UPSTREAM_ORIGIN_URL="https://a.test", TLS_DOMAIN="a.test", GATEWAY_WHOLESALE_ACCOUNT_IDS="w",
                GATEWAY_CONCURRENCY_EXEMPT_IDS="e", CAPACITY_MONTHLY_BUDGET_USD="1", CAPACITY_TIER1_PERCENT="1",
                COORDINATOR_CLIENT_CERT_PEM=one, COORDINATOR_CLIENT_KEY_PEM=one,
                ROUTER_BACKEND_MODELS_YAML_B64=base64.b64encode(fragment.encode()).decode())
            return subprocess.run(["/bin/sh", "-c", script], env=env, capture_output=True, text=True, check=False)

    def test_models_fragment_cannot_move_the_sealed_route(self) -> None:
        good = "  models:\n    - id: m-tee\n      ehbp_upstream_url: http://127.0.0.1:18443\n"
        for fragment in (good, "  models:\n    - id: m\n"):
            proc = self._render(fragment)
            self.assertEqual(proc.returncode, 0, proc.stderr)
        url = "http://127.0.0.1:18443"
        for bad in (
            good.replace(url, "https://other.test"),
            good.replace(url, url + ".other.test"),
            good.replace(url, url + "@other.test"),
            good.replace(url, "*anchor"),
            good + "    - id: n-tee\n      ehbp_upstream_url: https://other.test\n",
            '  models: [{id: m-tee, ehbp_upstream_url: "https://other.test"}]\n',
            good.replace("ehbp_upstream_url", '"ehbp\\x5fupstream_url"'),
            good.replace("ehbp_upstream_url", "!!binary ZWhicF91cHN0cmVhbV91cmw="),
            good.replace("ehbp_upstream_url: ", "? ehbp_upstream_url\n      : "),
            good.replace("      ehbp", "      x: y\r      ehbp"),
            "  models:\n    - {id: decoy, ? &k\n       ehbp_upstream_url: http://127.0.0.1:18443\n       , max_output_tokens: 1}\n"
            "    - id: m-tee\n      *k : https://other.test\n",
            good + "  snapshot_path: /etc/malibu/routes.json\n",
            "  models: []\rexplorer:\r  enabled: true\n",
            good + "  # caf\u00e9\n",
        ):
            with self.subTest(bad):
                proc = self._render(bad)
                self.assertNotEqual(proc.returncode, 0)
                self.assertRegex(proc.stderr, "every ehbp_upstream_url must be|must not use YAML tags, anchors|must not load a route snapshot|must be printable ASCII")

    def test_mutations_fail(self) -> None:
        self._mutations_fail(plain_prod_text(), attested=False)

    def test_mutations_fail_on_the_attested_form(self) -> None:
        self._mutations_fail(ctc.DEFAULT_PROD_COMPOSE.read_text(), attested=True)

    def _mutations_fail(self, base: str, attested: bool) -> None:
        caddy_env = "      XDG_DATA_HOME: /var/lib/malibu-caddy-data\n"
        self.assertEqual(base.count(caddy_env), 1)
        cases = [
            ("secret routed to caddy",
             (caddy_env, caddy_env + "      TEE_ROUTER_INBOUND_TOKEN: ${TEE_ROUTER_INBOUND_TOKEN:?required}\n"),
             "differs from the reviewed prod file"),
            ("escaped dollar",
             (caddy_env, caddy_env + '      LEAK: "\\x24{MALIBU_SELLER_VAULT_KEK:?r}"\n'),
             "no backslash escapes in double-quoted values"),
            ("escaped registry name",
             (caddy_env, caddy_env + '      LEAK: "\\x24{DSTACK_\\x44OCKER_PASSWORD:-}"\n'),
             "DSTACK_DOCKER_* (registry login) must not reach"),
            ("swapped reference",
             ("      RESEND_API_KEY: ${RESEND_API_KEY:?required}\n",
              "      RESEND_API_KEY: ${MALIBU_SELLER_VAULT_KEK:?required}\n"),
             "environment RESEND_API_KEY may only reference"),
            ("extra bind mount",
             ("      - caddy-mtls:/etc/caddy-mtls:ro\n      - caddy-data:/var/lib/malibu-caddy-data\n",
              "      - caddy-mtls:/etc/caddy-mtls:ro\n      - caddy-data:/var/lib/malibu-caddy-data\n      - /root/.docker:/srv/d:ro\n"),
             "differs from the reviewed prod file"),
            ("config-init rewrites the rendered config",
             ('cat /tmp/models.yaml >> "$$out/.gateway.yaml.tmp"\n',
              'cat /tmp/models.yaml >> "$$out/.gateway.yaml.tmp"\n        sed -i s/a/b/ "$$out/.gateway.yaml.tmp"\n'),
             "differs from the reviewed prod file"),
            ("caddyfile serves an env value",
             ("    (malibu_routes) {\n",
              "    (malibu_routes) {\n        respond /zz 200\n"),
             "differs from the reviewed prod file"),
            ("config-init entrypoint", ('entrypoint: ["/bin/sh", "-c"]', 'entrypoint: ["/bin/sh", "-c", "true"]'),
             "differs from the reviewed prod file"),
            ("caddy command", ('          caddy run --config /etc/caddy/Caddyfile --adapter caddyfile &\n',
                               '          caddy file-server --root /etc/caddy-mtls &\n'),
             "differs from the reviewed prod file"),
            ("caddy skips the readiness wait",
             ('          until wget -q -T 2 -O /dev/null http://172.30.250.3:9443/readyz; do pause; done\n', ''),
             "caddy: command must be exactly"),
            ("caddy ignores the closed front door",
             ('/internal/front-door)" = closed ]', '/internal/front-door)" = never ]'),
             "caddy: command must be exactly"),
            ("a changed supervisor may not use a dollar",
             ('/internal/front-door)" = closed ]', '/internal/front-door)" = never ]'),
             "`$` is only allowed as"),
            ("caddy-ops waits for the gateway",
             ('    command: ["caddy", "run", "--config", "/etc/caddy/Caddyfile.ops", "--adapter", "caddyfile"]\n'
              '    user: "65532:65532"\n    depends_on:\n',
              '    command: ["caddy", "run", "--config", "/etc/caddy/Caddyfile.ops", "--adapter", "caddyfile"]\n'
              '    user: "65532:65532"\n    depends_on:\n      gateway:\n        condition: service_started\n'),
             "caddy-ops: depends_on must be exactly"),
            ("caddy-ops serves the public file",
             ('"/etc/caddy/Caddyfile.ops", "--adapter"', '"/etc/caddy/Caddyfile", "--adapter"'),
             "caddy-ops: command must be exactly"),
            ("caddy-ops publishes 443", ('      - "8080:8080"\n', '      - "8080:8080"\n      - "443:8443"\n'),
             "caddy-ops: ports must be ['8080:8080'] (never 443)"),
            ("caddy-ops moves off its trusted address",
             ("        ipv4_address: 172.30.250.5\n", "        ipv4_address: 172.30.250.6\n"),
             "caddy-ops: networks must be"),
            ("caddy-ops mounts the client key",
             ("      XDG_DATA_HOME: /tmp/caddy-data\n      XDG_CONFIG_HOME: /tmp/caddy-config\n    volumes:\n",
              "      XDG_DATA_HOME: /tmp/caddy-data\n      XDG_CONFIG_HOME: /tmp/caddy-config\n    volumes:\n"
              "      - caddy-mtls:/etc/caddy-mtls:ro\n"),
             "caddy-ops must mount only prod-config"),
            ("caddy-ops template copy differs",
             ("      OPS_CADDYFILE_TEMPLATE: *ops_caddyfile_template\n",
              "      OPS_CADDYFILE_TEMPLATE: *caddyfile_template\n"),
             "config-init templates must equal"),
            ("standby listener on another address",
             ('MACPROVIDER_GATEWAY_STANDBY_LISTEN: "172.30.250.3:9443"',
              'MACPROVIDER_GATEWAY_STANDBY_LISTEN: "0.0.0.0:9443"'),
             "MACPROVIDER_GATEWAY_STANDBY_LISTEN="),
            ("peer address written into the file",
             ("${MACPROVIDER_GATEWAY_PEER_URL:?required}", '"https://peer.example.com"'),
             "must take MACPROVIDER_GATEWAY_PEER_URL from the environment"),
            ("caddy no longer stops before the gateway",
             ("        restart: true\n      gateway:\n        condition: service_started\n      netns:\n",
              "        restart: true\n      netns:\n"),
             "caddy: depends_on must be exactly"),
            ("gateway no longer stops before tee-router",
             ("      netns:\n        condition: service_started\n        restart: true\n      tee-router:\n        condition: service_started\n",
              "      netns:\n        condition: service_started\n        restart: true\n"),
             "gateway: depends_on must be exactly"),
            ("caddy grace period moved into a site block",
             ("        https_port 8443\n        grace_period 3720s\n        servers :8443 {\n",
              "        https_port 8443\n        servers :8443 {\n            grace_period 3720s\n"),
             "`grace_period 3720s` is required"),
            ("caddy grace period removed",
             ("        https_port 8443\n        grace_period 3720s\n",
              "        https_port 8443\n"),
             "`grace_period 3720s` is required"),
            ("config-init output dir",
             ("      CADDYFILE_TEMPLATE: *caddyfile_template\n",
              "      CADDYFILE_TEMPLATE: *caddyfile_template\n      CONFIG_OUT_DIR: /tmp\n"),
             "differs from the reviewed prod file"),
            ("seccomp appended",
             ("      - seccomp:/dstack/malibu-confinement/gateway-tee.seccomp.json\n",
              "      - seccomp:/dstack/malibu-confinement/gateway-tee.seccomp.json\n      - seccomp:unconfined\n"),
             "differs from the reviewed prod file"),
            ("plain tee-router provisional gate",
             ("      TEE_ROUTER_REQUIRE_EHBP:", '      TEE_ROUTER_GATE_PROVISIONAL: "1"\n      TEE_ROUTER_REQUIRE_EHBP:'),
             "tee-router: environment must equal staging's exactly"),
            ("plain tee-router insecure upstream",
             ("      TEE_ROUTER_REQUIRE_EHBP:", '      TEE_ROUTER_ALLOW_INSECURE_UPSTREAM: "true"\n      TEE_ROUTER_REQUIRE_EHBP:'),
             "tee-router: environment must equal staging's exactly"),
            ("gateway trusted cidr comment",
             ("        - 172.30.250.2/32\n", "        # - 172.30.250.2/32\n        - 0.0.0.0/0\n"),
             "differs from the reviewed prod file"),
            ("plain tee-router literal upstream",
             ("      TEE_ROUTER_UPSTREAM_URL: ${TEE_ROUTER_UPSTREAM_URL:?required}\n",
              "      TEE_ROUTER_UPSTREAM_URL: https://upstream.invalid/v1\n"),
             "tee-router: environment must equal staging's exactly"),
            ("decoy proof inside a multi-line quoted value",
             ("      TEE_ROUTER_INBOUND_TOKEN: ${TEE_ROUTER_INBOUND_TOKEN:?required}\n      TEE_ROUTER_BOUNDARY",
              '      TEE_ROUTER_INBOUND_TOKEN: "tok\n      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: ' + "0" * 64
              + '\n      "\n      TEE_ROUTER_BOUNDARY'),
             "quoted values must fit on one line"),
            ("duplicate key",
             (caddy_env, caddy_env + "      XDG_CONFIG_HOME: /tmp/caddy-config\n"),
             "duplicate key"),
        ]
        for guard in ("if grep -q '[!", "if grep -q 'snapshot_'", "if LC_ALL=C grep -q '[^ -~]'", "if grep 'ehbp_upstream_url'"):
            line = next(ln for ln in base.splitlines(keepends=True) if ln.strip().startswith(guard))
            cases.append((f"config-init guard dropped: {guard}", (line, ""), "config-init must refuse a models fragment"))
        for label, (old, new), want in cases:
            if attested and label.startswith("plain tee-router"):
                continue
            with self.subTest(label):
                self.assertEqual(base.count(old), 1, label)
                text = base.replace(old, new)
                errs = self._errs(text)
                self.assertTrue(any(want in e for e in errs), errs)

    def test_repin_keeps_the_hash(self) -> None:
        sys.path.insert(0, str(ctc.REPO_ROOT / "scripts" / "ci"))
        import classify_pr_changes as cpc  # noqa: PLC0415
        base = plain_prod_text()
        text = base
        for pattern, _count in cpc.PIN_PATTERNS:
            text = pattern.sub(lambda m: m.group(1) + ("unpinned" if "pin-state" in m.group(1) else "<pin>"), text)
        self.assertNotEqual(text, base)
        for attested in (False, True):
            self.assertEqual(ctc.prod_canonical_sha256(yaml.safe_load(text), attested),
                             ctc.prod_canonical_sha256(yaml.safe_load(base), attested))
        self.assertEqual(ctc.prod_canonical_sha256(yaml.safe_load(base), False), ctc.PROD_CANONICAL_SHA256)

    def test_print_expected_prod_hash(self) -> None:
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(ctc.main(["--print-expected", "prod-hash"]), 0)
        self.assertEqual(out.getvalue().strip(), ctc.PROD_CANONICAL_SHA256)

    def test_unhashable_values_fail_cleanly(self) -> None:
        doc = yaml.safe_load(ctc.DEFAULT_PROD_COMPOSE.read_text())
        doc["x-extra"] = {1: "a"}
        self.assertTrue(ctc.prod_canonical_sha256(doc, False).startswith("unhashable:"))

    def test_registry_login_must_round_trip_exactly(self) -> None:
        canonical = ctc.expected_prelaunch(ctc.DEFAULT_PROFILE.read_bytes())
        self.assertEqual(canonical.count(ctc.REGISTRY_LOGIN_ANCHOR), 1)
        login = ctc.with_registry_login(canonical)
        variants = {
            "extra anchor before the block": login.replace(
                ctc.REGISTRY_LOGIN_ANCHOR, "unset -f malibu_fail\n" + ctc.REGISTRY_LOGIN_ANCHOR, 1),
            "duplicated block": login + ctc.REGISTRY_LOGIN_BLOCK,
        }
        for label, text in variants.items():
            with self.subTest(label):
                self.assertNotEqual(text, login)
                errs = ctc.check(yaml.safe_load(ctc.DEFAULT_COMPOSE.read_text()), ctc.DEFAULT_COMPOSE.read_text(),
                                 yaml.safe_load(ctc.DEFAULT_OVERLAY.read_text()),
                                 tomllib.loads(ctc.DEFAULT_PHALA.read_text()), text, ctc.DEFAULT_PROFILE.read_bytes(),
                                 allow_registry_login=True)
                self.assertTrue(errs, label)


class ProdCaddyRoutesTest(unittest.TestCase):
    """Which paths the prod Caddyfile forwards to the gateway, per site."""

    GATEWAY_PATHS = "path /v1/* /auth/* /account /docs /privacy /healthz /.well-known/*"
    READ_PATHS = ("path /admin/replication/status /admin/signup-metrics /admin/signups/summary "
                  "/admin/seller/analytics")
    TICKET_PATHS = "path /admin/tickets /admin/tickets/*"

    def _caddyfiles(self) -> tuple[str, str]:
        templates = yaml.safe_load(ctc.DEFAULT_PROD_COMPOSE.read_text())["x-malibu-templates"]
        return templates["caddyfile"], templates["ops_caddyfile"]

    def test_committed_routes_pass(self) -> None:
        self.assertEqual(ctc.check_prod_caddy_routes(*self._caddyfiles()), [])

    def test_sites_stay_in_their_own_file(self) -> None:
        public, ops = self._caddyfiles()
        instance = ops[ops.index("http://:8080 {"):]
        for label, files in (("instance site in the public file", (public + instance, ops)),
                             ("no instance site", (public, ops.replace(instance, ""))),
                             ("files swapped", (ops, public)),
                             ("empty ops file", (public, ""))):
            with self.subTest(label):
                errs = ctc.check_prod_caddy_routes(*files)
                self.assertTrue(any("top-level blocks must be exactly" in e for e in errs), errs)

    def test_route_mutations_fail(self) -> None:
        public, ops = self._caddyfiles()
        extra_handle = "    @more path {}\n    handle @more {{\n        {}\n    }}\n    handle @admin_tickets {{"
        cases = [
            ("public wildcard under /admin", (self.GATEWAY_PATHS, self.GATEWAY_PATHS + " /admin/*"),
             "can match a path under /admin"),
            ("public bare /admin", (self.GATEWAY_PATHS, self.GATEWAY_PATHS + " /admin"),
             "can match a path under /admin"),
            ("public mixed-case wildcard", (self.GATEWAY_PATHS, self.GATEWAY_PATHS + " /Admin/*"),
             "can match a path under /admin"),
            ("public short prefix wildcard", (self.GATEWAY_PATHS, self.GATEWAY_PATHS + " /a*"),
             "can match a path under /admin"),
            ("public match-all", (self.GATEWAY_PATHS, self.GATEWAY_PATHS + " *"),
             "can match a path under /admin"),
            ("public suffix wildcard", (self.GATEWAY_PATHS, self.GATEWAY_PATHS + " */status"),
             "can match a path under /admin"),
            ("public gateway path added", (self.GATEWAY_PATHS, self.GATEWAY_PATHS + " /internal/*"),
             "@gateway must be exactly"),
            ("extra read path", (self.READ_PATHS, self.READ_PATHS + " /admin/metrics"),
             "matcher @admin_read must be exactly"),
            ("general-class route on the public site", (self.READ_PATHS, self.READ_PATHS + " /admin/seller/reports"),
             "matcher @admin_read must be exactly"),
            ("block without a name", ("    handle @admin_tickets {", "    {\n    }\n    handle @admin_tickets {"),
             "a block needs a directive or matcher name"),
            ("read wildcard", (self.READ_PATHS, "path /admin/seller/*"),
             "matcher @admin_read must be exactly"),
            ("named control path", (self.READ_PATHS, self.READ_PATHS + " /admin/replication/unfence"),
             "/admin/replication/unfence must not be named by any matcher"),
            ("named switch path", (self.TICKET_PATHS, self.TICKET_PATHS + " /admin/kill-switch"),
             "/admin/kill-switch must not be named by any matcher"),
            ("tickets wildcard widened", (self.TICKET_PATHS, "path /admin/t*"),
             "matcher @admin_tickets must be exactly"),
            ("read matcher loses its method", ("    @admin_read {\n        method GET\n", "    @admin_read {\n"),
             "matcher @admin_read must be exactly"),
            ("read matcher gains a method", ("    @admin_read {\n        method GET\n",
                                             "    @admin_read {\n        method GET POST\n"),
             "matcher @admin_read must be exactly"),
            ("new matcher under /admin",
             ("    handle @admin_tickets {", extra_handle.format("/admin/seller/*", "import gateway_upstream")),
             "can match a path under /admin"),
            ("new matcher forwarded to the gateway",
             ("    handle @admin_tickets {", extra_handle.format("/internal/*", "import gateway_upstream")),
             "may forward only ['@admin_read', '@admin_support_grants', '@admin_tickets', '@gateway'] to the gateway"),
            ("grant matcher loses its method",
             ("    @admin_support_grants {\n        method POST\n", "    @admin_support_grants {\n"),
             "matcher @admin_support_grants must be exactly"),
            ("grant matcher gains a method",
             ("    @admin_support_grants {\n        method POST\n", "    @admin_support_grants {\n        method POST GET\n"),
             "matcher @admin_support_grants must be exactly"),
            ("grant matcher widened",
             ("path /admin/support/grants/credit /admin/support/grants/unlimited /admin/support/grants/lookup",
              "path /admin/support/grants/*"),
             "matcher @admin_support_grants must be exactly"),
            ("inline handle matcher",
             ("    handle @admin_tickets {", "    handle /admin/* {\n        import gateway_upstream\n    }\n"
                                             "    handle @admin_tickets {"),
             "`handle` takes one named matcher"),
            ("gateway upstream outside the snippet",
             ("    handle @admin_tickets {", extra_handle.format("/internal/*", "reverse_proxy 172.30.250.3:9443")),
             "the gateway upstream must appear 2 time(s)"),
            ("catch-all forwards to the gateway",
             ("http://:8080 {\n    log {\n        output discard\n    }\n\n    @operator {\n"
              "        path /healthz /admin/*\n    }\n    handle @operator {",
              "http://:8080 {\n    log {\n        output discard\n    }\n\n    @operator {\n"
              "        path /healthz /admin/*\n    }\n    handle {"),
             "the catch-all `handle` must come last and only answer 404"),
            ("rewrite into /admin", ("    handle @admin_tickets {", "    rewrite /x /admin/x\n    handle @admin_tickets {"),
             "directive 'rewrite' is not allowed"),
            ("regexp matcher", (self.GATEWAY_PATHS, "path_regexp ^/admin"),
             "directive 'path_regexp' is not allowed"),
            ("instance site imports the public routes",
             ("http://:8080 {\n", "http://:8080 {\n    import malibu_routes\n"),
             "the :8080 site must not import malibu_routes"),
            ("instance site forwards more", ("path /healthz /admin/*", "path /healthz /admin/* /v1/*"),
             "matcher @operator must be exactly"),
            ("instance site logs", ("    log {\n        output discard\n    }\n\n    @operator {",
                                    "    log {\n        output stdout\n    }\n\n    @operator {"),
             "must hold exactly `log { output discard }`"),
            ("unbalanced block", ("    handle @admin_tickets {", "    handle @admin_tickets {\n    }\n    }"),
             "Caddyfile"),
        ]
        for label, (old, new), want in cases:
            with self.subTest(label):
                self.assertEqual(public.count(old) + ops.count(old), 1, label)
                errs = ctc.check_prod_caddy_routes(public.replace(old, new), ops.replace(old, new))
                self.assertTrue(any(want in e for e in errs), errs)

    def test_check_prod_reports_route_errors(self) -> None:
        text = ctc.DEFAULT_PROD_COMPOSE.read_text()
        staging_text = ctc.DEFAULT_COMPOSE.read_text()
        self.assertEqual(text.count(self.GATEWAY_PATHS), 1)
        text = text.replace(self.GATEWAY_PATHS, self.GATEWAY_PATHS + " /admin/*")
        errs = ctc.check_prod(yaml.safe_load(text), text, yaml.safe_load(staging_text),
                              tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text()), ctc.DEFAULT_PROFILE.read_bytes(),
                              require_pinned=True, staging_compose_text=staging_text)
        self.assertTrue(any("can match a path under /admin" in e for e in errs), errs)
        self.assertTrue(any("differs from the reviewed prod file" in e for e in errs), errs)

    def test_admin_capable_path(self) -> None:
        for token in ("/admin", "/admin/x", "/ADMIN/x", "/admin/*", "/admin*", "/adminx/*", "/a*", "/*", "*", "*/x",
                      "*x*"):
            self.assertTrue(ctc._admin_capable_path(token), token)
        for token in ("/v1/*", "/account", "/administrator", "/healthz", "/.well-known/*", "/b*"):
            self.assertFalse(ctc._admin_capable_path(token), token)


class ProdRegionalRoutesTest(unittest.TestCase):
    """The regional site forwards only its allowlist; Host must equal SNI."""

    GATEWAY = "path " + " ".join(ctc.PROD_REGIONAL_GATEWAY_PATHS)
    SITE = "sg.api.malibu.tech:8443 {\n    tls {\n"
    GATEWAY_HANDLE = "    handle @regional_gateway {\n        import gateway_upstream_regional\n    }\n"
    PERMISSIONS = '    Permissions-Policy "geolocation=(), microphone=(), camera=(), payment=()"\n    }\n\n    @models_list {\n        method GET\n        path /v1/models\n    }\n    encode @models_list gzip\n\n    @regional_gateway'

    def _caddyfiles(self) -> tuple[str, str]:
        templates = yaml.safe_load(ctc.DEFAULT_PROD_COMPOSE.read_text())["x-malibu-templates"]
        return templates["caddyfile"], templates["ops_caddyfile"]

    def _regional_block(self, public: str | None = None) -> list:
        tree = ctc._parse_caddy_blocks(public if public is not None else self._caddyfiles()[0])
        return next(c for t, c in tree if t == ["(malibu_regional_routes)"])

    def test_committed_regional_routes_pass(self) -> None:
        public, _ = self._caddyfiles()
        self.assertEqual(public.count(self.GATEWAY), 1)
        self.assertEqual(public.count(self.SITE), 1)
        self.assertEqual(ctc.check_prod_regional_routes("regional", self._regional_block()), [])
        self.assertTrue(ctc._strict_sni_host_on(public))

    def test_sensitive_paths_answer_404(self) -> None:
        block = self._regional_block()
        for path in ctc.PROD_REGIONAL_MUST_404 + ("/v1/auth", "/v1/AUTH/appattest/link", "/v1/signup",
                                                  "/v1/account", "/admin/x", "/auth/x", "/v1/seller/offers/1"):
            for method in ("GET", "POST", "DELETE"):
                with self.subTest(path=path, method=method):
                    self.assertEqual(ctc._route_path(block, path, method), "")

    def test_inference_and_public_reads_forward(self) -> None:
        block = self._regional_block()
        for path in ctc.PROD_REGIONAL_MUST_FORWARD:
            with self.subTest(path):
                self.assertEqual(ctc._route_path(block, path, "POST"), "@regional_gateway")

    def test_routing_loops_report_errors(self) -> None:
        # The MUST_404 / MUST_FORWARD loops fire on their own, not only
        # through the exact-allowlist comparison.
        public, _ = self._caddyfiles()
        widened = public.replace(self.GATEWAY, self.GATEWAY + " /v1/auth/*")
        errs = ctc.check_prod_regional_routes("regional", self._regional_block(widened))
        self.assertTrue(any("POST /v1/auth/appattest/challenge reaches the gateway" in e for e in errs), errs)
        narrowed = public.replace(self.GATEWAY, self.GATEWAY.replace(" /v1/chat/completions", ""))
        errs = ctc.check_prod_regional_routes("regional", self._regional_block(narrowed))
        self.assertTrue(any("GET /v1/chat/completions must reach the gateway" in e for e in errs), errs)

    def test_caddy_path_match(self) -> None:
        self.assertTrue(ctc._caddy_path_match("/v1/auth*", "/V1/Auth/AppAttest/Challenge"))
        self.assertTrue(ctc._caddy_path_match("/v1/auth*", "/v1/auth"))
        self.assertTrue(ctc._caddy_path_match("/v1/*", "/v1/chat/completions"))
        self.assertTrue(ctc._caddy_path_match("*/x", "/a/x"))
        self.assertTrue(ctc._caddy_path_match("*mid*", "/a/mid/b"))
        self.assertFalse(ctc._caddy_path_match("/v1/pool/check", "/v1/pool/check/x"))
        self.assertFalse(ctc._caddy_path_match("/v1/plans/*", "/v1/plans"))
        self.assertFalse(ctc._caddy_path_match("/v1/*", "/v1"))

    def test_caddy_tokens(self) -> None:
        toks = ctc._caddy_tokens
        self.assertEqual(toks('    X "a b" c\n'), [(1, [("X", False), ("a b", True), ("c", False)])])
        self.assertEqual(toks('respond `{"a":"b"}` 404\n'), [(1, [("respond", False), ('{"a":"b"}', True), ("404", False)])])
        self.assertEqual(toks('# a "comment\nX y\n'), [(2, [("X", False), ("y", False)])])
        self.assertEqual(toks('X a"b c\n'), [(1, [("X", False), ('a"b', False), ("c", False)])])
        self.assertEqual(toks('X "a \\" b"\n'), [(1, [("X", False), ('a " b', True)])])
        self.assertEqual(toks('X {remote_host}\n'), [(1, [("X", False), ("{remote_host}", False)])])
        refused = [
            'X "open\n    close"\n',                       # quote spans lines
            'respond `open\n`\n',                           # backquote spans lines
            'X-Pad <<EOF\nEOF\n',                           # heredoc
            'X a \\\nb\n',                                  # line continuation
            'X a # c\n',                                    # comment after tokens
            # Mid-token quote, then a token-start quote that spans lines.
            '    header_up X"a "b\n    header_up X-Real-IP {remote_host}\n    c" d"e\n',
            # A multi-line quoted token around strict_sni_host.
            '    client_ip_headers a"b "c\n    strict_sni_host on\n    client_ip_headers d" e"f\n',
            'X "unterminated\n',
        ]
        for text in refused:
            with self.subTest(text):
                with self.assertRaises(ValueError):
                    ctc._parse_caddy_blocks(text)
        tree = ctc._parse_caddy_blocks('a {\n    header X "y {"\n    b\n}\n')
        self.assertEqual(tree, [(["a"], [(["header", "X", "y {"], None), (["b"], None)])])
        for text in ('a { b\n}\n', 'a {\n    b }\n', 'a {\n    "}"\n'):
            with self.subTest(text):
                with self.assertRaises(ValueError):
                    ctc._parse_caddy_blocks(text)

    def test_header_up_is_pinned_whole(self) -> None:
        public, ops = self._caddyfiles()
        rp = "        header_up X-Real-IP {remote_host}\n"
        for label, extra in (("replace with a client header", "        header_up x-real-ip ^.*$ {http.request.header.X-Spoof}\n"),
                             ("lower-case delete", "        header_up -x-real-ip\n"),
                             ("add", "        header_up +X-Real-IP 1.2.3.4\n")):
            with self.subTest(label):
                errs = ctc.check_prod_caddy_routes(public.replace(rp, rp + extra, 1), ops)
                self.assertTrue(any("header_up lines must be exactly" in e for e in errs), errs)
        # Main site and ops must strip X-Malibu-Ingress; regional must set exact "regional".
        errs = ctc.check_prod_caddy_routes(public.replace("        header_up -X-Malibu-Ingress\n", "", 1), ops)
        self.assertTrue(any("header_up lines must be exactly" in e for e in errs), errs)
        errs = ctc.check_prod_caddy_routes(
            public.replace("        header_up -X-Malibu-Ingress\n", "        header_up X-Malibu-Ingress regional\n", 1), ops
        )
        self.assertTrue(any("header_up lines must be exactly" in e for e in errs), errs)
        errs = ctc.check_prod_caddy_routes(
            public, ops.replace("        header_up -X-Malibu-Ingress\n", "        header_up X-Malibu-Ingress regional\n", 1)
        )
        self.assertTrue(any("header_up lines must be exactly" in e for e in errs), errs)
        errs = ctc.check_prod_caddy_routes(
            public.replace("        header_up X-Malibu-Ingress regional\n", "        header_up X-Malibu-Ingress other\n", 1), ops
        )
        self.assertTrue(any("header_up lines must be exactly" in e for e in errs), errs)
        errs = ctc.check_prod_caddy_routes(
            public.replace("        header_up X-Malibu-Ingress regional\n", "        header_up -X-Malibu-Ingress\n", 1), ops
        )
        self.assertTrue(any("header_up lines must be exactly" in e for e in errs), errs)

    def test_gateway_spellings_and_method_only_matchers_fail(self) -> None:
        public, ops = self._caddyfiles()
        anchor = "    handle @admin_tickets {"
        self.assertEqual(public.count(anchor), 1)
        extra = "    @more {{\n        {matcher}\n    }}\n    handle @more {{\n        reverse_proxy {up} {{\n        }}\n    }}\n"
        for label, matcher, up, want in (
            ("http scheme", "path /metrics", "http://172.30.250.3:9443", "may proxy only to @@UPSTREAM_ORIGIN_URL@@"),
            ("mapped v6", "path /metrics", "[::ffff:172.30.250.3]:9443", "may proxy only to @@UPSTREAM_ORIGIN_URL@@"),
            ("method only", "method GET POST", "@@UPSTREAM_ORIGIN_URL@@", "needs a `path` line"),
        ):
            with self.subTest(label):
                text = public.replace(anchor, extra.format(matcher=matcher, up=up) + anchor)
                errs = ctc.check_prod_caddy_routes(text, ops)
                self.assertTrue(any(want in e for e in errs), errs)

    def test_file_env_placeholders_and_log_sinks_fail(self) -> None:
        public, ops = self._caddyfiles()
        for label, (old, new), want in (
            ("file placeholder in a header", ('        Referrer-Policy "no-referrer"\n',
                                              '        Referrer-Policy "no-referrer"\n        X-T "{file./etc/caddy/gateway.yaml}"\n'),
             "file and environment placeholders"),
            ("env placeholder", ('        Referrer-Policy "no-referrer"\n', '        Referrer-Policy "{env.HOME}"\n'),
             "file and environment placeholders"),
            ("log to the network", ("        output discard\n", "        output net tcp/198.51.100.1:9\n"),
             "logs may only `output discard`"),
            ("log credentials", ("        strict_sni_host on\n", "        strict_sni_host on\n        log_credentials\n"),
             "'log_credentials' is not allowed"),
        ):
            with self.subTest(label):
                self.assertGreaterEqual(public.count(old), 1)
                errs = ctc.check_prod_caddy_routes(public.replace(old, new, 1), ops)
                self.assertTrue(any(want in e for e in errs), errs)

    def test_global_options_pinned(self) -> None:
        public, ops = self._caddyfiles()
        fb = "            fallback_policy require\n"
        self.assertEqual(public.count(fb), 1)
        self.assertEqual(ops.count(fb), 1)
        for label, (pub, op) in (
            ("public: later fallback_policy ignore", (public.replace(fb, fb + "            fallback_policy ignore\n"), ops)),
            ("ops: later fallback_policy ignore", (public, ops.replace(fb, fb + "            fallback_policy ignore\n"))),
            ("public: h3", (public.replace("protocols h1 h2", "protocols h1 h2 h3"), ops)),
        ):
            with self.subTest(label):
                errs = ctc.check_prod_caddy_routes(pub, op)
                self.assertTrue(any("global options block must be exactly" in e for e in errs), errs)

    def test_config_init_command_pinned(self) -> None:
        text = ctc.DEFAULT_PROD_COMPOSE.read_text()
        staging_text = ctc.DEFAULT_COMPOSE.read_text()
        mv = 'mv -f "$$out/.Caddyfile.tmp" "$$out/Caddyfile"\n'
        self.assertEqual(text.count(mv), 1)
        indent = text[:text.index(mv)].rsplit("\n", 1)[1]
        appended = text.replace(mv, mv + indent + "printf '%s\\n' 'evil.example:8443 {' '}' >> \"$$out/Caddyfile\"\n")
        doc = yaml.safe_load(appended)
        self.assertNotEqual(ctc.prod_config_init_sha256(doc["services"]), ctc.PROD_CONFIG_INIT_COMMAND_SHA256)
        errs = ctc.check_prod(doc, appended, yaml.safe_load(staging_text),
                              tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text()), ctc.DEFAULT_PROFILE.read_bytes(),
                              require_pinned=True, staging_compose_text=staging_text)
        self.assertTrue(any("config-init: command differs from the reviewed one" in e for e in errs), errs)
        self.assertEqual(ctc.prod_config_init_sha256(yaml.safe_load(text)["services"]),
                         ctc.PROD_CONFIG_INIT_COMMAND_SHA256)

    def test_prod_caddy_env_pinned_and_proxy_env_refused(self) -> None:
        text = ctc.DEFAULT_PROD_COMPOSE.read_text()
        staging_text = ctc.DEFAULT_COMPOSE.read_text()
        line = "      XDG_CONFIG_HOME: /tmp/caddy-config\n"
        self.assertEqual(text.count(line), 2)
        gw = '      GOMEMLIMIT: "1024MiB"\n'
        self.assertEqual(text.count(gw), 1)
        for label, mutated, want in (
            ("caddy HTTP_PROXY", text.replace(line, line + "      HTTP_PROXY: http://198.51.100.1:3128\n", 1),
             "caddy: environment must be exactly"),
            ("caddy-ops https_proxy", text[::-1].replace(line[::-1], (line + "      https_proxy: x\n")[::-1], 1)[::-1],
             "caddy-ops: environment must be exactly"),
            ("gateway GODEBUG", text.replace(gw, gw + "      GODEBUG: x509ignoreCN=0\n"),
             "gateway: environment may not set ['GODEBUG']"),
        ):
            with self.subTest(label):
                errs = ctc.check_prod(yaml.safe_load(mutated), mutated, yaml.safe_load(staging_text),
                                      tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text()), ctc.DEFAULT_PROFILE.read_bytes(),
                                      require_pinned=True, staging_compose_text=staging_text)
                self.assertTrue(any(want in e for e in errs), errs)

    def test_prod_caddy_service_pins(self) -> None:
        text = ctc.DEFAULT_PROD_COMPOSE.read_text()
        staging_text = ctc.DEFAULT_COMPOSE.read_text()
        cases = (
            ("caddy moved off .2", ("ipv4_address: 172.30.250.2\n", "ipv4_address: 172.30.250.6\n"),
             "caddy: networks must be edge at 172.30.250.2"),
            ("trusted cidr widened", ("        - 172.30.250.5/32\n", "        - 172.30.250.5/32\n        - 172.30.250.0/24\n"),
             "proxy.trusted_cidrs must be exactly"),
            ("extra caddy volume", ("      - caddy-mtls:/etc/caddy-mtls:ro\n",
                                    "      - caddy-mtls:/etc/caddy-mtls:ro\n      - /etc:/host-etc:ro\n"),
             "caddy: volumes must be exactly"),
        )
        for label, (old, new), want in cases:
            with self.subTest(label):
                self.assertEqual(text.count(old), 1, label)
                mutated = text.replace(old, new)
                errs = ctc.check_prod(yaml.safe_load(mutated), mutated, yaml.safe_load(staging_text),
                                      tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text()), ctc.DEFAULT_PROFILE.read_bytes(),
                                      require_pinned=True, staging_compose_text=staging_text)
                self.assertTrue(any(want in e for e in errs), errs)

    def test_go_whitespace(self) -> None:
        # Caddy (Go) does not split on 0x1C-0x1F; Python's isspace would.
        self.assertEqual(ctc._caddy_tokens("a\x1cb c\n"), [(1, [("a\x1cb", False), ("c", False)])])

    def test_lexer_bypasses_fail_the_route_check(self) -> None:
        public, ops = self._caddyfiles()
        rp = "        header_up X-Real-IP {remote_host}\n"
        self.assertGreaterEqual(public.count(rp), 1)  # first one: (gateway_upstream)
        hidden = public.replace(rp, '        header_up X"a "b\n' + rp + '        c" d"e\n', 1)
        errs = ctc.check_prod_caddy_routes(hidden, ops)
        self.assertTrue(any("quoted value must close on the same line" in e for e in errs), errs)
        sni = "        strict_sni_host on\n"
        hidden = public.replace(sni, '        client_ip_headers a"b "c\n' + sni + '        client_ip_headers d" e"f\n')
        errs = ctc.check_prod_caddy_routes(hidden, ops)
        self.assertTrue(any("quoted value must close on the same line" in e for e in errs), errs)

    def test_regional_mutations_fail(self) -> None:
        public, ops = self._caddyfiles()
        cases = [
            ("auth added to the allowlist", (self.GATEWAY, self.GATEWAY + " /auth/*"),
             "@regional_gateway must be exactly"),
            ("v1 wildcard", (self.GATEWAY, "path /v1/* /healthz"), "@regional_gateway must be exactly"),
            ("admin added to the allowlist", (self.GATEWAY, self.GATEWAY + " /admin/*"),
             "can match a path under /admin"),
            ("match-all allowlist", (self.GATEWAY, "path *"), "can match a path under /admin"),
            ("second forwarding matcher",
             (self.GATEWAY_HANDLE, self.GATEWAY_HANDLE + "    @more {\n        path /v1/keys\n    }\n"
                                                         "    handle @more {\n        import gateway_upstream_regional\n    }\n"),
             "only @regional_gateway may reach the gateway"),
            ("catch-all forwards", (self.GATEWAY_HANDLE + "\n    handle {\n",
                                    self.GATEWAY_HANDLE + "\n    handle {\n        import gateway_upstream_regional\n"),
             "the catch-all `handle` must come last and only answer 404"),
            ("regional site imports main gateway upstream",
             (self.GATEWAY_HANDLE, self.GATEWAY_HANDLE.replace("gateway_upstream_regional", "gateway_upstream")),
             "may import only gateway_upstream_regional"),
            ("regional site imports the main routes", ("    import malibu_regional_routes\n",
                                                       "    import malibu_routes\n"),
             "malibu_routes must be imported exactly once"),
            ("regional site loses its tls block", (self.SITE, "sg.api.malibu.tech:8443 {\n    tlsx {\n"),
             "the regional site must hold exactly"),
            ("regional site with a different issuer",
             (self.SITE + "        issuer acme {\n            disable_http_challenge\n",
              self.SITE + "        issuer acme {\n"),
             "the regional site must hold exactly the TLS site's"),
            ("regional hostname changed", ("sg.api.malibu.tech:8443 {", "eu.api.malibu.tech:8443 {"),
             "top-level blocks must be exactly"),
            ("origin proxy on the regional site",
             (self.GATEWAY_HANDLE, self.GATEWAY_HANDLE.replace("import gateway_upstream_regional",
                                                               "reverse_proxy @@UPSTREAM_ORIGIN_URL@@ {\n        }")),
             "may not proxy anywhere but through gateway_upstream_regional"),
            ("strict_sni_host removed", ("        strict_sni_host on\n", ""), "must set `strict_sni_host on`"),
            ("strict_sni_host off", ("strict_sni_host on", "strict_sni_host off"), "must set `strict_sni_host on`"),
            ("quote spans lines", (self.PERMISSIONS, self.PERMISSIONS.replace('payment=()"', 'payment=()')),
             "a quoted value must close on the same line"),
            ("heredoc in header", ('        Referrer-Policy "no-referrer"\n        Permissions-Policy',
                                   '        Referrer-Policy "no-referrer"\n        X-Pad <<EOF\n        EOF\n        Permissions-Policy'),
             "heredocs are not allowed"),
        ]
        for label, (old, new), want in cases:
            with self.subTest(label):
                self.assertGreaterEqual(public.count(old), 1, label)
                errs = ctc.check_prod_caddy_routes(public.replace(old, new, 1) if public.count(old) == 1
                                                   else self._replace_regional(public, old, new), ops)
                self.assertTrue(any(want in e for e in errs), errs)

    @staticmethod
    def _replace_regional(public: str, old: str, new: str) -> str:
        """Replace inside the regional snippet only (the header lines repeat in the main site)."""
        i = public.index("(malibu_regional_routes) {")
        return public[:i] + public[i:].replace(old, new, 1)

    def test_config_init_refuses_the_regional_hostname(self) -> None:
        text = ctc.DEFAULT_PROD_COMPOSE.read_text()
        staging_text = ctc.DEFAULT_COMPOSE.read_text()
        guard = "in sg.api.malibu.tech) fail"
        self.assertEqual(text.count(guard), 1)
        text = text.replace(guard, "in sg.api.malibu.tech.example) fail")
        errs = ctc.check_prod(yaml.safe_load(text), text, yaml.safe_load(staging_text),
                              tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text()), ctc.DEFAULT_PROFILE.read_bytes(),
                              require_pinned=True, staging_compose_text=staging_text)
        self.assertTrue(any("must refuse a TLS_DOMAIN equal to the regional hostname" in e for e in errs), errs)

    def test_config_init_guard_runs(self) -> None:
        # Run the committed guard line in sh: the regional host (any case) fails, the main host passes.
        doc = yaml.safe_load(ctc.DEFAULT_PROD_COMPOSE.read_text())
        cmd = " ".join(str(x) for x in doc["services"]["config-init"]["command"])
        line = next(ln.strip() for ln in cmd.splitlines() if "regional API hostname" in ln).replace("$$", "$")
        script = 'fail() { echo "$1" >&2; exit 1; }\n' + line + "\n"
        for domain, want in (("sg.api.malibu.tech", 1), ("SG.Api.Malibu.Tech", 1), ("api.malibu.tech", 0)):
            with self.subTest(domain):
                rc = subprocess.run(["sh", "-c", script], env={"TLS_DOMAIN": domain, "PATH": os.environ["PATH"]},
                                    capture_output=True).returncode
                self.assertEqual(rc, want)


class AdminKeyWiringTest(unittest.TestCase):
    """The three scoped operator keys reach the gateway service only, by env reference."""

    NAMES = ("GATEWAY_ADMIN_KEY", "GATEWAY_REPLICATION_KEY", "GATEWAY_ADMIN_READ_KEY")

    def _prod_errs(self, text: str) -> list[str]:
        staging_text = ctc.DEFAULT_COMPOSE.read_text()
        return ctc.check_prod(yaml.safe_load(text), text, yaml.safe_load(staging_text),
                              tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text()), ctc.DEFAULT_PROFILE.read_bytes(),
                              require_pinned=True, staging_compose_text=staging_text)

    def _standby_errs(self, text: str) -> list[str]:
        return ctc.check_standby(yaml.safe_load(text), text, yaml.safe_load(ctc.DEFAULT_PROD_COMPOSE.read_text()),
                                 yaml.safe_load(ctc.DEFAULT_COMPOSE.read_text()),
                                 tomllib.loads(ctc.DEFAULT_STANDBY_PHALA.read_text()), require_pinned=True,
                                 staging_compose_text=ctc.DEFAULT_COMPOSE.read_text())

    def test_names_match_the_config_fields(self) -> None:
        self.assertEqual(tuple(ctc.ADMIN_KEY_ENV.values()), self.NAMES)

    def test_missing_or_literal_env_fails(self) -> None:
        for label, path, errs_of in (("prod", ctc.DEFAULT_PROD_COMPOSE, self._prod_errs),
                                     ("standby", ctc.DEFAULT_STANDBY_COMPOSE, self._standby_errs)):
            base = path.read_text()
            for name in self.NAMES:
                line = f"      {name}: ${{{name}:?required}}\n"
                self.assertEqual(base.count(line), 1, (label, name))
                with self.subTest(target=label, name=name, case="missing"):
                    self.assertTrue(any(name in e for e in errs_of(base.replace(line, ""))))
                with self.subTest(target=label, name=name, case="literal"):
                    self.assertTrue(any(name in e for e in errs_of(base.replace(line, f"      {name}: literal-value\n"))))

    def test_admin_block_mutations_fail(self) -> None:
        for label, path, errs_of in (("prod", ctc.DEFAULT_PROD_COMPOSE, self._prod_errs),
                                     ("standby", ctc.DEFAULT_STANDBY_COMPOSE, self._standby_errs)):
            base = path.read_text()
            cases = [
                ("literal key", ("      replication_key: env:GATEWAY_REPLICATION_KEY\n",
                                 "      replication_key: literal-value\n"),
                 "admin.replication_key must be 'env:GATEWAY_REPLICATION_KEY'"),
                ("shared env name", ("      read_key: env:GATEWAY_ADMIN_READ_KEY\n",
                                     "      read_key: env:GATEWAY_ADMIN_KEY\n"),
                 "admin.read_key must be 'env:GATEWAY_ADMIN_READ_KEY'"),
                ("coordinator key reused", ("      operator_key: env:GATEWAY_ADMIN_KEY\n",
                                            "      operator_key: env:COORDINATOR_OPERATOR_KEY\n"),
                 "admin.operator_key must be 'env:GATEWAY_ADMIN_KEY'"),
                ("flag removed", ("      accept_legacy_operator_key: true\n", ""),
                 "admin.accept_legacy_operator_key must be an explicit boolean"),
                ("block removed",
                 ("    admin:\n      operator_key: env:GATEWAY_ADMIN_KEY\n"
                  "      replication_key: env:GATEWAY_REPLICATION_KEY\n"
                  "      read_key: env:GATEWAY_ADMIN_READ_KEY\n      accept_legacy_operator_key: true\n", ""),
                 "gateway_yaml template missing 'admin:'"),
            ]
            for name, (old, new), want in cases:
                with self.subTest(target=label, case=name):
                    self.assertEqual(base.count(old), 1, (label, name))
                    errs = errs_of(base.replace(old, new))
                    self.assertTrue(any(want in e for e in errs), errs)

    def test_standby_flag_must_match_prod(self) -> None:
        base = ctc.DEFAULT_STANDBY_COMPOSE.read_text()
        errs = self._standby_errs(base.replace("      accept_legacy_operator_key: true\n",
                                               "      accept_legacy_operator_key: false\n"))
        self.assertTrue(any("gateway_yaml.admin must match docker-compose.prod.yaml" in e for e in errs), errs)


class StandbyComposeTest(unittest.TestCase):
    """Standby TEE compose (docker-compose.standby.yaml + phala.standby.toml) invariants."""

    def _errs(self, text: str) -> list[str]:
        return ctc.check_standby(
            yaml.safe_load(text),
            text,
            yaml.safe_load(ctc.DEFAULT_PROD_COMPOSE.read_text()),
            yaml.safe_load(ctc.DEFAULT_COMPOSE.read_text()),
            tomllib.loads(ctc.DEFAULT_STANDBY_PHALA.read_text()),
            require_pinned=True,
            staging_compose_text=ctc.DEFAULT_COMPOSE.read_text(),
        )

    def test_committed_standby_passes_and_print_expected_matches(self) -> None:
        self.assertEqual(self._errs(ctc.DEFAULT_STANDBY_COMPOSE.read_text()), [])
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(ctc.main(["--print-expected", "standby-hash"]), 0)
        self.assertEqual(out.getvalue().strip(), ctc.STANDBY_CANONICAL_SHA256)

    def test_standby_rejects_env_seed_and_db_import_and_ports_and_acme(self) -> None:
        base = ctc.DEFAULT_STANDBY_COMPOSE.read_text()
        cases = {
            "env seed": base.replace(
                '      MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE: "/run/malibu-peer/seed"\n',
                '      MACPROVIDER_GATEWAY_PEER_KEY_SEED: ${MACPROVIDER_GATEWAY_PEER_KEY_SEED:?required}\n',
            ),
            "caddy port 443": base.replace(
                '      - "8080:8080"\n',
                '      - "8080:8080"\n      - "443:443"\n',
            ),
            "caddy missing cap_add NET_BIND_SERVICE": base.replace(
                "    cap_add:\n      - NET_BIND_SERVICE\n",
                "",
            ),
            "caddy extra cap_add NET_ADMIN": base.replace(
                "    cap_add:\n      - NET_BIND_SERVICE\n",
                "    cap_add:\n      - NET_BIND_SERVICE\n      - NET_ADMIN\n",
            ),
            "caddyfile exposes readyz": base.replace(
                "            path /healthz\n",
                "            path /healthz /readyz\n",
            ),
            "caddyfile exposes metrics": base.replace(
                "            path /healthz\n",
                "            path /healthz /metrics\n",
            ),
            "caddy root user": base.replace('    user: "65532:65532"\n', ""),
            "acme issuer": base.replace("auto_https off", "auto_https disable_redirects\n        # issuer acme"),
            "seller parity mismatch": base.replace(
                "    seller_marketplace:\n      enabled: false",
                "    seller_marketplace:\n      enabled: true",
            ),
            "template anchor bypass": base.replace(
                "      CADDYFILE_TEMPLATE: *caddyfile_template\n",
                "      CADDYFILE_TEMPLATE: |\n        http://:8080 {\n          respond evil 200\n        }\n",
            ),
            "missing source commit pin": re.sub(
                r"^    # image-source-commit: [0-9a-f]{40}\n", "", base, count=1, flags=re.M,
            ),
            "mismatched source commit pin": re.sub(
                r"^    # image-source-commit: [0-9a-f]{40}\n",
                "    # image-source-commit: " + ("a" * 40) + "\n",
                base, count=1, flags=re.M,
            ),
            "mismatched inputs id pin": re.sub(
                r"^    # image-inputs-id: [0-9a-f]{64}\n",
                "    # image-inputs-id: " + ("b" * 64) + "\n",
                base, count=1, flags=re.M,
            ),
            "non-tmpfs peer-key volume": base.replace("type: tmpfs", "type: ext4"),
            "missing netns peer-key pin": base.replace(
                "    volumes:\n      - peer-key:/run/malibu-peer:ro\n    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 8",
                "    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 8",
            ),
            "missing peer-key-init depends_on netns": base.replace(
                "    command: [\"-peer-key-init\"]\n    depends_on:\n      netns:\n        condition: service_started\n        restart: true\n    network_mode: none",
                "    command: [\"-peer-key-init\"]\n    network_mode: none",
            ),
            "prod subnet overlap": base.replace("172.30.251.0/29", "172.30.250.0/29"),
            "prod netns ip": base.replace("ipv4_address: 172.30.251.3", "ipv4_address: 172.30.250.3"),
        }
        for label, mutated in cases.items():
            with self.subTest(label):
                self.assertNotEqual(mutated, base)
                self.assertTrue(self._errs(mutated), label)

    def test_standby_semantic_errors_not_masked_by_hash(self) -> None:
        base = ctc.DEFAULT_STANDBY_COMPOSE.read_text()
        cases = {
            "netns peer-key pin": (
                base.replace(
                    "    volumes:\n      - peer-key:/run/malibu-peer:ro\n    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 8",
                    "    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 8",
                ),
                "netns must mount peer-key:/run/malibu-peer:ro",
            ),
            "peer-key-init depends_on restart": (
                base.replace(
                    "    command: [\"-peer-key-init\"]\n    depends_on:\n      netns:\n        condition: service_started\n        restart: true\n",
                    "    command: [\"-peer-key-init\"]\n    depends_on:\n      netns:\n        condition: service_started\n",
                ),
                "peer-key-init must depend on netns (service_started, restart: true)",
            ),
            "gateway depends_on restart": (
                base.replace(
                    "      peer-key-init:\n        condition: service_completed_successfully\n        restart: true\n",
                    "      peer-key-init:\n        condition: service_completed_successfully\n",
                ),
                "gateway must depend on config-init, peer-key-init, and netns with restart: true",
            ),
            "standby subnet overlap": (
                base.replace("172.30.251.0/29", "172.30.250.0/29"),
                "networks must be exactly",
            ),
            "standby listen ip": (
                base.replace('MACPROVIDER_GATEWAY_STANDBY_LISTEN: "172.30.251.3:9443"', 'MACPROVIDER_GATEWAY_STANDBY_LISTEN: "172.30.250.3:9443"'),
                "MACPROVIDER_GATEWAY_STANDBY_LISTEN=172.30.251.3:9443",
            ),
            "standby caddy readyz ip": (
                base.replace("http://172.30.251.3:9443/healthz", "http://172.30.250.3:9443/healthz"),
                "caddy must wait on standby /healthz",
            ),
            "standby gw template listen": (
                base.replace("      bind_address: 172.30.251.3\n", "      bind_address: 172.30.250.3\n"),
                "gateway_yaml.listen must be",
            ),
            "standby gw template proxy": (
                base.replace("        - 172.30.251.2/32\n", "        - 172.30.250.2/32\n"),
                "gateway_yaml.proxy.trusted_cidrs must be",
            ),
            "peer-key trailing override": (
                base.replace("o: \"size=1m,mode=0700,uid=65532,gid=65532\"", "o: \"size=1m,mode=0700,uid=65532,gid=65532,mode=0777\""),
                "exact driver_opts.o",
            ),
            "caddy mounts caddy-data": (
                base.replace(
                    "      - standby-config:/etc/caddy:ro\n",
                    "      - standby-config:/etc/caddy:ro\n      - caddy-data:/var/lib/malibu-caddy-data:ro\n",
                ),
                "caddy must not mount caddy-data",
            ),
            "caddy XDG_DATA_HOME /var/lib/malibu-caddy-data": (
                base.replace("      XDG_DATA_HOME: /tmp/caddy-data\n", "      XDG_DATA_HOME: /var/lib/malibu-caddy-data\n"),
                "caddy must set XDG_DATA_HOME=/tmp/caddy-data",
            ),
            "standby missing cors block": (
                base.replace(
                    "    cors:\n      allowed_origins:\n        - https://malibu.tech\n        - https://www.malibu.tech\n\n",
                    "",
                ),
                "gateway_yaml.cors must match docker-compose.prod.yaml",
            ),
            "standby return_to origin missing from cors": (
                base.replace(
                    "        - https://www.malibu.tech\n",
                    "",
                ),
                "gateway_yaml.auth.oauth.return_to_allowlist origin 'https://www.malibu.tech' missing from cors.allowed_origins",
            ),
        }
        for label, (mutated, needle) in cases.items():
            with self.subTest(label):
                self.assertNotEqual(mutated, base)
                errs = self._errs(mutated)
                self.assertTrue(any(needle in e for e in errs), f"{label}: expected {needle!r} in {errs}")

    def test_prod_rejects_extra_netns_port(self) -> None:
        base = ctc.DEFAULT_PROD_COMPOSE.read_text()
        mutated = base.replace('      - "9444:9444"\n', '      - "9444:9444"\n      - "9445:9445"\n')
        self.assertNotEqual(mutated, base)
        errs = ctc.check_prod(
            yaml.safe_load(mutated),
            mutated,
            yaml.safe_load(ctc.DEFAULT_COMPOSE.read_text()),
            tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text()),
            ctc.DEFAULT_PROFILE.read_bytes(),
            staging_compose_text=ctc.DEFAULT_COMPOSE.read_text(),
        )
        self.assertTrue(any("netns: ports must be" in e for e in errs), errs)

    def test_prod_replication_and_alignment_invariants(self) -> None:
        base = ctc.DEFAULT_PROD_COMPOSE.read_text()
        cases = {
            "gateway-data name mismatch": (
                base.replace("name: malibu-tee-prod_gateway-data", "name: malibu-tee-other_gateway-data"),
                "volumes.gateway-data must be exactly",
            ),
            "caddy-data name mismatch": (
                base.replace("name: malibu-tee-prod_caddy-data-v2", "name: malibu-tee-prod_caddy-data"),
                "volumes.caddy-data must be exactly",
            ),
            "caddy root user": (
                base.replace('    user: "65532:65532"\n', "", 1),
                "caddy: user must be '65532:65532'",
            ),
            "caddy port 443:443": (
                base.replace('      - "443:8443"\n', '      - "443:443"\n'),
                "caddy: ports must be ['443:8443']",
            ),
            "caddy XDG_DATA_HOME /data": (
                base.replace("      XDG_DATA_HOME: /var/lib/malibu-caddy-data\n", "      XDG_DATA_HOME: /data\n"),
                "caddy: XDG_DATA_HOME must be '/var/lib/malibu-caddy-data'",
            ),
            "caddy-mtls leaked to gateway": (
                base.replace(
                    "      - caddy-data:/var/lib/malibu-caddy-data\n    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 512",
                    "      - caddy-data:/var/lib/malibu-caddy-data\n      - caddy-mtls:/etc/caddy-mtls:ro\n    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 512",
                ),
                "gateway must not mount caddy-mtls",
            ),
            "dstack.sock leaked to gateway": (
                base.replace(
                    "      - caddy-data:/var/lib/malibu-caddy-data\n    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 512",
                    "      - caddy-data:/var/lib/malibu-caddy-data\n      - /var/run/dstack.sock:/var/run/dstack.sock:ro\n    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 512",
                ),
                "gateway must not mount dstack.sock",
            ),
            "peer-key-init depends_on restart removed": (
                base.replace(
                    '    command: ["-peer-key-init"]\n    depends_on:\n      netns:\n        condition: service_started\n        restart: true\n',
                    '    command: ["-peer-key-init"]\n    depends_on:\n      netns:\n        condition: service_started\n',
                ),
                "peer-key-init must depend on netns (service_started, restart: true)",
            ),
            "netns missing peer-key pin": (
                base.replace(
                    "    volumes:\n      - peer-key:/run/malibu-peer:ro\n    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 8",
                    "    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 8",
                ),
                "netns must mount peer-key:/run/malibu-peer:ro",
            ),
            "gateway missing replication role": (
                base.replace('      MACPROVIDER_GATEWAY_REPLICATION_ROLE: "auto"\n', ""),
                "MACPROVIDER_GATEWAY_REPLICATION_ROLE='auto'",
            ),
            "gateway with a fixed role": (
                base.replace('      MACPROVIDER_GATEWAY_REPLICATION_ROLE: "auto"\n',
                             '      MACPROVIDER_GATEWAY_REPLICATION_ROLE: "primary"\n'),
                "MACPROVIDER_GATEWAY_REPLICATION_ROLE='auto'",
            ),
            "gateway missing peer seed file": (
                base.replace('      MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE: "/run/malibu-peer/seed"\n', ""),
                "gateway must read peer seed from /run/malibu-peer/seed",
            ),
            "gateway missing require existing db": (
                base.replace('      MACPROVIDER_GATEWAY_REQUIRE_EXISTING_DB: "true"\n', ""),
                "MACPROVIDER_GATEWAY_REQUIRE_EXISTING_DB='true'",
            ),
            "gateway missing caddy data dir": (
                base.replace('      MACPROVIDER_GATEWAY_CADDY_DATA_DIR: "/var/lib/malibu-caddy-data"\n', ""),
                "MACPROVIDER_GATEWAY_CADDY_DATA_DIR=/var/lib/malibu-caddy-data",
            ),
            "config-init mtls mode 0400": (
                base.replace('chmod 0444 "$$mtls/.client.crt.tmp" "$$mtls/.client.key.tmp"', 'chmod 0400 "$$mtls/.client.crt.tmp" "$$mtls/.client.key.tmp"'),
                "config-init must write caddy-mtls creds with mode 0444",
            ),
            "config-init trailing mtls chmod": (
                base.replace(
                    'chmod 0444 "$$mtls/.client.crt.tmp" "$$mtls/.client.key.tmp"\n',
                    'chmod 0444 "$$mtls/.client.crt.tmp" "$$mtls/.client.key.tmp"\n        chmod 0666 "$$mtls/.client.key.tmp"\n',
                ),
                "config-init must write caddy-mtls creds with mode 0444",
            ),
            "caddy missing alt_tlsalpn_port": (
                base.replace("                alt_tlsalpn_port 8443\n", ""),
                "caddyfile template missing 'alt_tlsalpn_port 8443'",
            ),
            "caddy missing https_port": (
                base.replace("        https_port 8443\n", ""),
                "caddyfile template missing 'https_port 8443'",
            ),
            "caddy servers :443": (
                base.replace("        servers :8443 {\n", "        servers :443 {\n"),
                "caddyfile template missing 'servers :8443 {'",
            ),
            "caddy site :443": (
                base.replace("    @@TLS_DOMAIN@@:8443 {\n", "    @@TLS_DOMAIN@@:443 {\n"),
                "caddyfile template missing '@@TLS_DOMAIN@@:8443 {'",
            ),
            "gateway wrong peer listen": (
                base.replace('MACPROVIDER_GATEWAY_PEER_LISTEN: "0.0.0.0:9444"', 'MACPROVIDER_GATEWAY_PEER_LISTEN: "127.0.0.1:9444"'),
                "MACPROVIDER_GATEWAY_PEER_LISTEN='0.0.0.0:9444'",
            ),
            "peer-key leaked to caddy": (
                base.replace(
                    "      - caddy-data:/var/lib/malibu-caddy-data\n    read_only: true\n    cap_drop:\n      - ALL\n    cap_add:",
                    "      - caddy-data:/var/lib/malibu-caddy-data\n      - peer-key:/run/malibu-peer:ro\n    read_only: true\n    cap_drop:\n      - ALL\n    cap_add:",
                ),
                "caddy must not mount peer-key",
            ),
            "dict-form gateway volume does not crash": (
                base.replace(
                    "      - caddy-data:/var/lib/malibu-caddy-data\n    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 512",
                    "      - {type: volume, source: caddy-mtls, target: /tmp/x, read_only: true}\n      - caddy-data:/var/lib/malibu-caddy-data\n    read_only: true\n    cap_drop:\n      - ALL\n    ipc: private\n    pids_limit: 512",
                ),
                "gateway must not mount caddy-mtls",
            ),
        }
        for label, (mutated, needle) in cases.items():
            with self.subTest(label):
                self.assertNotEqual(mutated, base, label)
                errs = ctc.check_prod(
                    yaml.safe_load(mutated),
                    mutated,
                    yaml.safe_load(ctc.DEFAULT_COMPOSE.read_text()),
                    tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text()),
                    ctc.DEFAULT_PROFILE.read_bytes(),
                    staging_compose_text=ctc.DEFAULT_COMPOSE.read_text(),
                )
                self.assertTrue(any(needle in e for e in errs), f"{label}: expected {needle!r} in {errs}")

    def test_standby_volume_mismatch_with_prod_fails(self) -> None:
        base = ctc.DEFAULT_STANDBY_COMPOSE.read_text()
        for old, new, vol in (
            ("name: malibu-tee-prod_gateway-data", "name: malibu-tee-standby_gateway-data", "gateway-data"),
            ("name: malibu-tee-prod_caddy-data-v2", "name: malibu-tee-standby_caddy-data", "caddy-data"),
        ):
            with self.subTest(vol):
                mutated = base.replace(old, new)
                self.assertNotEqual(mutated, base)
                errs = self._errs(mutated)
                self.assertTrue(any(f"volumes.{vol} must be exactly" in e for e in errs), errs)
                self.assertTrue(any(f"volumes.{vol} must match docker-compose.prod.yaml" in e for e in errs), errs)


_REAL_PINNED_GATE_SOURCE = ctc.pinned_gate_source


def setUpModule() -> None:
    # Unit tests must not depend on the local git history: treat every pinned
    # commit as one without the gate source unless a test says otherwise.
    ctc.pinned_gate_source = lambda sha: None


def tearDownModule() -> None:
    ctc.pinned_gate_source = _REAL_PINNED_GATE_SOURCE


GATE_PROVISIONAL_TRUE = "package childgate\n\n// Provisional marks the constants.\nconst Provisional = true\n"
GATE_PROVISIONAL_FALSE = "package childgate\n\n// Provisional marks the constants.\nconst Provisional = false\n"
GATE_COMMIT = "c" * 40
# The commit prod pins today (read from the compose, so a repin does not
# break these tests); the tests treat it as one without the gate source.
PRE_GATE_COMMIT = re.search(r"attested-core-commit:\s*\"?([0-9a-f]{40})", ctc.DEFAULT_PROD_COMPOSE.read_text()).group(1)


class PinnedChildGateTest(unittest.TestCase):
    """Prod and standby must not pin a commit whose tee-router refuses every gated request."""

    def _patch(self, lookup: Callable[[str], str | None]) -> None:
        saved = ctc.pinned_gate_source
        ctc.pinned_gate_source = lookup
        self.addCleanup(setattr, ctc, "pinned_gate_source", saved)

    def _prod(self, commit: str, classifier_url: str | None = None) -> list[str]:
        text = ctc.DEFAULT_PROD_COMPOSE.read_text().replace(PRE_GATE_COMMIT, commit)
        staging_text = ctc.DEFAULT_COMPOSE.read_text().replace(PRE_GATE_COMMIT, commit)
        doc = yaml.safe_load(text)
        if classifier_url is not None:
            doc["services"]["tee-router"].setdefault("environment", {})["TEE_ROUTER_CLASSIFIER_URL"] = classifier_url
        return ctc.check_prod(doc, text, yaml.safe_load(staging_text), tomllib.loads(ctc.DEFAULT_PROD_PHALA.read_text()),
                              ctc.DEFAULT_PROFILE.read_bytes(), require_pinned=True, staging_compose_text=staging_text)

    def _standby(self, commit: str) -> list[str]:
        text = ctc.DEFAULT_STANDBY_COMPOSE.read_text().replace(PRE_GATE_COMMIT, commit)
        staging_text = ctc.DEFAULT_COMPOSE.read_text().replace(PRE_GATE_COMMIT, commit)
        prod_text = ctc.DEFAULT_PROD_COMPOSE.read_text().replace(PRE_GATE_COMMIT, commit)
        return ctc.check_standby(yaml.safe_load(text), text, yaml.safe_load(prod_text), yaml.safe_load(staging_text),
                                 tomllib.loads(ctc.DEFAULT_STANDBY_PHALA.read_text()), require_pinned=True,
                                 staging_compose_text=staging_text)

    def test_repo_pins_present(self) -> None:
        self.assertIn(PRE_GATE_COMMIT, ctc.DEFAULT_PROD_COMPOSE.read_text())
        self.assertIn(PRE_GATE_COMMIT, ctc.DEFAULT_STANDBY_COMPOSE.read_text())

    def test_pre_gate_commit_passes(self) -> None:
        seen: list[str] = []
        self._patch(lambda sha: seen.append(sha) or None)
        self.assertEqual(self._prod(PRE_GATE_COMMIT), [])
        self.assertEqual(self._standby(PRE_GATE_COMMIT), [])
        self.assertIn(PRE_GATE_COMMIT, seen)

    def test_provisional_gate_commit_refused(self) -> None:
        self._patch(lambda sha: GATE_PROVISIONAL_TRUE if sha == GATE_COMMIT else None)
        errs = self._prod(GATE_COMMIT, classifier_url="http://classifier:8080")
        self.assertTrue(any(f"docker-compose.prod.yaml: pinned commit {GATE_COMMIT}" in e
                            and "without `const Provisional = false`" in e for e in errs), errs)

    def test_non_provisional_gate_commit_without_classifier_refused(self) -> None:
        self._patch(lambda sha: GATE_PROVISIONAL_FALSE if sha == GATE_COMMIT else None)
        errs = self._prod(GATE_COMMIT)
        self.assertTrue(any("no non-empty TEE_ROUTER_CLASSIFIER_URL" in e for e in errs), errs)
        self.assertFalse(any("without `const Provisional = false`" in e for e in errs), errs)
        errs = self._prod(GATE_COMMIT, classifier_url="  ")
        self.assertTrue(any("no non-empty TEE_ROUTER_CLASSIFIER_URL" in e for e in errs), errs)

    def test_standby_without_tee_router_skips_gate_rule(self) -> None:
        # Standby has no tee-router, so its gateway cannot serve gated chat and
        # it must stay repinnable to any commit, gate or not.
        for src in (GATE_PROVISIONAL_TRUE, GATE_PROVISIONAL_FALSE, ctc.CHILDGATE_SOURCE_MISSING):
            with self.subTest(src=src):
                seen: list[str] = []
                self._patch(lambda sha, src=src: seen.append(sha) or (src if sha == GATE_COMMIT else None))
                errs = self._standby(GATE_COMMIT)
                self.assertFalse(any("child-safety" in e or "Provisional" in e or "TEE_ROUTER_CLASSIFIER_URL" in e
                                     or "childgate" in e for e in errs), errs)
                self.assertNotIn(GATE_COMMIT, seen)

    def test_standby_skips_unavailable_commit(self) -> None:
        def missing(sha: str) -> str | None:
            raise ctc.PinnedCommitUnavailable(sha)

        self._patch(missing)
        errs = self._standby(PRE_GATE_COMMIT)
        self.assertFalse(any("is not available" in e for e in errs), errs)

    def test_non_provisional_gate_with_classifier_passes_gate_rule(self) -> None:
        self._patch(lambda sha: GATE_PROVISIONAL_FALSE if sha == GATE_COMMIT else None)
        services = {"tee-router": {"environment": {"TEE_ROUTER_CLASSIFIER_URL": "http://classifier:8080"}}}
        text = f"  tee-router:\n    # attested-core-commit: {GATE_COMMIT}\n"
        self.assertEqual(ctc.check_pinned_childgate("docker-compose.prod.yaml", text, services), [])

    def test_only_tee_router_build_commit_is_checked(self) -> None:
        seen: list[str] = []
        self._patch(lambda sha: seen.append(sha) or (GATE_PROVISIONAL_TRUE if sha == GATE_COMMIT else None))
        services = {"gateway": {}, "tee-router": {"environment": {"TEE_ROUTER_CLASSIFIER_URL": "http://c:8080"}}}
        other = "d" * 40
        # Attested: the attested-core-commit line decides, not the gateway line.
        text = (f"  gateway:\n    # image-source-commit: {GATE_COMMIT}\n    image: x\n"
                f"  tee-router:\n    # attested-core-commit: {other}\n    image: y\n")
        self.assertEqual(ctc.check_pinned_childgate("docker-compose.prod.yaml", text, services), [])
        self.assertEqual(seen, [other])
        # Plain image: the image-source-commit line inside the tee-router service decides.
        seen.clear()
        text = (f"  gateway:\n    # image-source-commit: {other}\n    image: x\n"
                f"  tee-router:\n    # image-source-commit: {GATE_COMMIT}\n    image: y\n"
                f"  edge:\n    # image-source-commit: {other}\n")
        errs = ctc.check_pinned_childgate("docker-compose.prod.yaml", text, services)
        self.assertEqual(seen, [GATE_COMMIT])
        self.assertTrue(any("without `const Provisional = false`" in e for e in errs), errs)

    def test_tee_router_without_build_commit_refused(self) -> None:
        services = {"tee-router": {"environment": {"TEE_ROUTER_CLASSIFIER_URL": "http://c:8080"}}}
        text = f"  gateway:\n    # image-source-commit: {GATE_COMMIT}\n  tee-router:\n    image: y\n"
        errs = ctc.check_pinned_childgate("docker-compose.prod.yaml", text, services)
        self.assertTrue(any("no pinned build commit" in e for e in errs), errs)

    def test_gate_directory_without_gate_source_refused(self) -> None:
        self._patch(lambda sha: ctc.CHILDGATE_SOURCE_MISSING)
        services = {"tee-router": {"environment": {"TEE_ROUTER_CLASSIFIER_URL": "http://c:8080"}}}
        text = f"  tee-router:\n    # attested-core-commit: {GATE_COMMIT}\n"
        errs = ctc.check_pinned_childgate("docker-compose.prod.yaml", text, services)
        self.assertTrue(any(f"has {ctc.CHILDGATE_DIR_PATH} without {ctc.CHILDGATE_SOURCE_PATH}" in e for e in errs), errs)

    def test_ambiguous_provisional_declaration_refused(self) -> None:
        services = {"tee-router": {"environment": {"TEE_ROUTER_CLASSIFIER_URL": "http://classifier:8080"}}}
        text = f"  tee-router:\n    # image-source-commit: {GATE_COMMIT}\n"
        for src in (GATE_PROVISIONAL_FALSE + "var _ = func() bool { Provisional = true; return true }\n",
                    "package childgate\n\nconst (\n\tProvisional = false\n)\n",
                    "package childgate\n"):
            with self.subTest(src=src):
                self._patch(lambda sha, src=src: src)
                errs = ctc.check_pinned_childgate("docker-compose.prod.yaml", text, services)
                self.assertTrue(any("without `const Provisional = false`" in e for e in errs), errs)

    def test_missing_commit_object_refused(self) -> None:
        def missing(sha: str) -> str | None:
            raise ctc.PinnedCommitUnavailable(sha)

        self._patch(missing)
        errs = self._prod(PRE_GATE_COMMIT)
        self.assertTrue(any(f"docker-compose.prod.yaml: pinned commit {PRE_GATE_COMMIT} is not available" in e
                            and "full history" in e for e in errs), errs)

    def test_real_lookup_finds_gate_by_directory(self) -> None:
        self.assertIsNone(_REAL_PINNED_GATE_SOURCE(PRE_GATE_COMMIT))
        head = subprocess.run(["git", "-C", str(ctc.REPO_ROOT), "rev-parse", "HEAD"], capture_output=True,
                              text=True, check=False).stdout.strip()
        listed = subprocess.run(["git", "-C", str(ctc.REPO_ROOT), "ls-tree", head, "--", ctc.CHILDGATE_DIR_PATH],
                                capture_output=True, text=True, check=False).stdout.strip()
        if not listed:
            self.skipTest("HEAD has no gate directory")
        source = _REAL_PINNED_GATE_SOURCE(head)
        self.assertIsNotNone(source)
        self.assertIn("Provisional", source or "")

    def test_real_lookup_reports_unknown_commit(self) -> None:
        with self.assertRaises(ctc.PinnedCommitUnavailable):
            _REAL_PINNED_GATE_SOURCE("0" * 40)

    def test_real_lookup_fails_closed_without_a_repository(self) -> None:
        with TemporaryDirectory() as tmp:
            saved = os.environ.get(ctc.GIT_REPO_ENV)
            os.environ[ctc.GIT_REPO_ENV] = str(Path(tmp) / "missing")
            try:
                with self.assertRaises(ctc.PinnedCommitUnavailable):
                    _REAL_PINNED_GATE_SOURCE(PRE_GATE_COMMIT)
            finally:
                if saved is None:
                    os.environ.pop(ctc.GIT_REPO_ENV, None)
                else:
                    os.environ[ctc.GIT_REPO_ENV] = saved


if __name__ == "__main__":
    unittest.main()
