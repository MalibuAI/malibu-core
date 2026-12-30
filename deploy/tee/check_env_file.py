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

    python3 deploy/tee/check_env_file.py --same-relay-ref <env-file> <env-file> [...]

(and `--sets-relay-ref <env-file>`, exit 0 when either value is set) checks
that every gateway env file carries the same relay buyer reference
(MALIBU_RELAY_BUYER_REF_SECRET, compared by digest, and the same normalized
MALIBU_RELAY_BASE_URLS), and prints only the secret's 8-hex fingerprint, the
one the gateway computes. The gateway-roll preflight runs it.
"""
import base64
import binascii
import hashlib
import json
import math
import re
import sys

try:  # Used for the models fragment when available (CI installs it).
    import yaml
except ImportError:  # pragma: no cover - the line-based fallback is used
    yaml = None
from urllib.parse import urlsplit

MIN_BYTES = {
    "MALIBU_SUPPORT_WEBHOOK_SECRET": 32,
    "MALIBU_SUPPORT_AGENT_TOKEN": 32,
    "MALIBU_SUPPORT_APPROVER_TOKEN": 32,
    "MALIBU_SUPPORT_GRANT_TOKEN": 32,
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
    "MALIBU_SUPPORT_GRANT_TOKEN",
)
# The gateway also refuses to start when support.grant_token equals any of
# these credentials (gateway/internal/config/{support,config}.go). Pairs with
# SCOPED_KEYS are checked by the loop over OTHER_CREDENTIALS + SCOPED_KEYS.
GRANT_TOKEN_ENV = "MALIBU_SUPPORT_GRANT_TOKEN"
GRANT_TOKEN_DISTINCT_FROM = (
    "MALIBU_SUPPORT_AGENT_TOKEN",
    "MALIBU_SUPPORT_APPROVER_TOKEN",
    "MALIBU_SUPPORT_WEBHOOK_SECRET",
    "MACPROVIDER_KEY_HASH_SECRET",
    "COORDINATOR_OPERATOR_KEY",
    "COORDINATOR_SERVICE_TOKEN",
    "COORDINATOR_PAYOUT_TOKEN",
)
HTTPS_ONLY = ("MALIBU_SUPPORT_WEBHOOK_URL", "MACPROVIDER_GATEWAY_PEER_URL")
APPATTEST_APP_ID_ENV = "APPATTEST_GUEST_APP_IDS"
APPATTEST_APP_ID_RE = re.compile(r"\A[A-Z0-9]{10}\.[A-Za-z0-9][A-Za-z0-9.-]{0,154}\Z")
# Optional gateway credential (`${NAME:-}` in the compose file): the name must
# be in the env file (allowed_envs is built from its keys), the value may be
# empty; when set it must be long enough, not repetitive, and differ from
# every other value in the env file (the gateway refuses reuse of its own
# credentials at startup; the file holds more of them than the gateway sees).
OPTIONAL_PAYOUT_TOKEN = "COORDINATOR_PAYOUT_TOKEN"
OPTIONAL_PAYOUT_TOKEN_MIN_BYTES = 32
# Optional relay video buyer reference (`${NAME:-}`, SPEC-006-R033): both
# names must be in the env file; empty values send no reference and refuse
# relay start frames. When set, every base is an absolute https URL without
# userinfo, query or fragment, listed once after normalization, and the
# secret matches RELAY_BUYER_REF_SECRET_RE and differs from every other value.
OPTIONAL_RELAY_BASE_URLS = "MALIBU_RELAY_BASE_URLS"
OPTIONAL_RELAY_BUYER_REF_SECRET = "MALIBU_RELAY_BUYER_REF_SECRET"
# 64 hex (openssl rand -hex 32) or at least 43 base64url characters
# (32 random bytes); always at least 32 bytes, with no whitespace.
RELAY_BUYER_REF_SECRET_RE = re.compile(r"[0-9A-Fa-f]{64}|[A-Za-z0-9_-]{43,}")
# The TEE takes the relay bases and the secret from the env only; the
# models fragment must not set them (config-init refuses it).
RELAY_FRAGMENT_KEYS = ("video_relay_base_urls", "video_buyer_ref_secret")
# Pass dark-config keys are pinned in the measured template; the models
# fragment must not set or override them (config-init refuses it).
PASS_FRAGMENT_KEYS = ("pass_replica_count", "pass_abuse_scoring")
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


def relay_env_value(env, name):
    """A relay value as the gateway receives it. Within the strict subset
    env_syntax_errors enforces, parse_env reads a value as the deploy tooling
    does (one pair of surrounding quotes removed, an unquoted " #" starts a
    comment), and it reaches the gateway as is.
    The per-file checks, the comparison and the fingerprint all use this."""
    return env.get(name, "")


def _relay_base_ok(raw):
    """The TEE rule for one relay base: an absolute https URL with a host, a
    numeric port if any, and no userinfo, query or fragment. It accepts a
    subset of what the gateway accepts (the gateway also allows http on a
    loopback host); gateway/internal/config/testdata/relay_base_vectors.json
    holds the shared cases."""
    u = urlsplit(raw)
    try:
        u.port
    except ValueError:
        return False
    return (u.scheme == "https" and bool(u.hostname) and not (u.username or u.password or u.query or u.fragment)
            and "?" not in raw and "#" not in raw)


def _normalize_video_base(raw):
    """The gateway's NormalizeVideoBaseURL: scheme and host lowercased, the
    default port and trailing slashes dropped, the path kept."""
    u = urlsplit(raw.strip())
    scheme, host = u.scheme.lower(), u.netloc.lower()
    if scheme == "https" and host.endswith(":443"):
        host = host[:-4]
    elif scheme == "http" and host.endswith(":80"):
        host = host[:-3]
    return f"{scheme}://{host}{u.path.rstrip('/')}"


def _truthy(value):
    """buyer_ref: true, also quoted ("true"). The gateway refuses a quoted
    value at startup; the preflight treats it as set so it fails early too."""
    return value is True or (isinstance(value, str) and value.strip().lower() == "true")


def _fragment_buyer_ref_models(env):
    """The video models of the models fragment that set buyer_ref: true, as
    (id, base_url or None). Parsed with PyYAML when it is installed, which
    handles every YAML form. Without it, a line-based reading covers block
    style only (one key per line); a flow-style mapping such as
    `{id: x, buyer_ref: true}` is then still seen through its buyer_ref text
    but its base_url is not, so the base check is skipped for it."""
    fragment = _b64(_unquoted(env.get("ROUTER_BACKEND_MODELS_YAML_B64", "")))
    if not fragment:
        return []
    text = fragment.decode("utf-8", "replace")
    if yaml is not None:
        try:
            doc = yaml.safe_load(text)
        except yaml.YAMLError:
            doc = None
        if isinstance(doc, dict):
            out = []
            for m in doc.get("video_models") or []:
                if isinstance(m, dict) and _truthy(m.get("buyer_ref")):
                    base = m.get("base_url")
                    out.append((str(m.get("id", "")), base if isinstance(base, str) and base.strip() else None))
            return out
    out, current = [], None
    for line in text.split("\n"):
        item = re.match(r"^ *- +(.*)$", line)
        body = item.group(1) if item else line.strip()
        if item:
            current = {"id": "", "base_url": None, "buyer_ref": False}
            out.append(current)
        if re.search(r"(?:^|[{,] *)['\"]?buyer_ref['\"]? *: *['\"]?(?:true|True|TRUE)\b", body):
            if current is None:
                current = {"id": "", "base_url": None, "buyer_ref": False}
                out.append(current)
            current["buyer_ref"] = True
        if current is not None:
            if m := re.match(r"^id *: *(\S+)", body):
                current["id"] = m.group(1).strip("'\"")
            if m := re.match(r"^base_url *: *(\S+)", body):
                current["base_url"] = m.group(1).strip("'\"")
    return [(m["id"], m["base_url"]) for m in out if m["buyer_ref"]]


def check_relay_buyer_ref(compose_text: str, env: dict[str, str]) -> list[str]:
    """Mirror the gateway's startup rules for the relay buyer reference, so
    an env file that passes here cannot stop the gateway from booting."""
    errors: list[str] = []
    bases_name, secret_name = OPTIONAL_RELAY_BASE_URLS, OPTIONAL_RELAY_BUYER_REF_SECRET
    has_bases = re.search(r"\$\{" + bases_name + r":-\}", compose_text) is not None
    has_secret = re.search(r"\$\{" + secret_name + r":-\}", compose_text) is not None
    bases_ok = secret_ok = False
    seen: set[str] = set()
    if has_bases:
        if bases_name not in env:
            errors.append(f"{bases_name}: missing (keep the name in the env file; an empty value is allowed)")
        else:
            for i, raw in enumerate(p.strip() for p in relay_env_value(env, bases_name).split(",")):
                if not raw:
                    continue
                if not _relay_base_ok(raw):
                    errors.append(f"{bases_name}: entry {i + 1} must be an absolute https URL without userinfo, query or fragment")
                    continue
                norm = _normalize_video_base(raw)
                if norm in seen:
                    errors.append(f"{bases_name}: entry {i + 1} repeats an earlier base (after normalization); the gateway refuses to start")
                seen.add(norm)
            bases_ok = bool(seen)
    if has_secret:
        if secret_name not in env:
            errors.append(f"{secret_name}: missing (keep the name in the env file; an empty value is allowed)")
        else:
            # The value exactly as the gateway reads it: no stripping, so
            # stray whitespace is refused here as it is there.
            secret = relay_env_value(env, secret_name)
            if secret:
                if not RELAY_BUYER_REF_SECRET_RE.fullmatch(secret) or len(set(secret)) == 1:
                    errors.append(f"{secret_name}: the TEE rule is 64 hex characters or at least 43 base64url "
                                  "characters, stricter than the gateway's own check; generate one with "
                                  "openssl rand -hex 32")
                else:
                    secret_ok = True
                for other in sorted(env):
                    if other != secret_name and secret == _unquoted(env[other]).strip():
                        errors.append(f"{secret_name}: must differ from {other}")
    flagged = _fragment_buyer_ref_models(env) if has_bases and has_secret else []
    if flagged and not (bases_ok and secret_ok):
        errors.append(f"ROUTER_BACKEND_MODELS_YAML_B64: a video model sets buyer_ref: true, so {bases_name} and "
                      f"{secret_name} must both be set and valid; the gateway refuses to start otherwise")
    elif flagged:
        default_base = _unquoted(env.get("ROUTER_BACKEND_BASE_URL", "")).strip()
        for i, (_, base) in enumerate(flagged):
            base = base or default_base
            if base and _normalize_video_base(base) not in seen:
                errors.append(f"ROUTER_BACKEND_MODELS_YAML_B64: buyer_ref model {i + 1} has a base_url that is not in "
                              f"{bases_name}; the gateway refuses to start")
    return errors


def relay_ref_fingerprint(secret):
    """The gateway's VideoBuyerRefFingerprint: 8 hex of SHA-256("fingerprint:" + secret)."""
    return hashlib.sha256(b"fingerprint:" + secret.encode()).hexdigest()[:8]


def check_same_relay_ref(env_texts):
    """Every gateway env file must carry the same relay buyer reference: the
    same secret (compared by digest) or none in all, and the same set of
    normalized relay bases. Returns (fingerprint or None, errors); never
    returns a secret."""
    errors, digests, bases = [], set(), set()
    for n, text in enumerate(env_texts, 1):
        syntax = env_syntax_errors(text)
        errors += [f"env file {n}: {e}" for e in syntax]
        env = dotenv_parse(text)  # the values the deploy tooling delivers
        secret = relay_env_value(env, OPTIONAL_RELAY_BUYER_REF_SECRET)
        if secret and not syntax and (not RELAY_BUYER_REF_SECRET_RE.fullmatch(secret) or len(set(secret)) == 1):
            errors.append(f"env file {n}: {OPTIONAL_RELAY_BUYER_REF_SECRET}: the TEE rule is 64 hex characters or at "
                          "least 43 base64url characters; generate one with openssl rand -hex 32")
        digests.add(hashlib.sha256(secret.encode()).hexdigest() if secret else "")
        raw = relay_env_value(env, OPTIONAL_RELAY_BASE_URLS)
        bases.add(frozenset(_normalize_video_base(p) for p in raw.split(",") if p.strip()))
    if errors:
        return None, errors
    if len(digests) > 1:
        if "" in digests:
            errors.append(f"{OPTIONAL_RELAY_BUYER_REF_SECRET}: set in some gateway env files but not all; "
                          "every gateway must use the same value")
        else:
            errors.append(f"{OPTIONAL_RELAY_BUYER_REF_SECRET}: differs between the gateway env files; "
                          "every gateway must use the same value")
    if len(bases) > 1:
        errors.append(f"{OPTIONAL_RELAY_BASE_URLS}: differs between the gateway env files")
    fingerprint = None
    if not errors and digests != {""}:
        env = dotenv_parse(env_texts[0])
        fingerprint = relay_ref_fingerprint(relay_env_value(env, OPTIONAL_RELAY_BUYER_REF_SECRET))
    return fingerprint, errors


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
    for key in RELAY_FRAGMENT_KEYS:
        if any(key in line for line in lines):
            errors.append(f"ROUTER_BACKEND_MODELS_YAML_B64: must not set {key} (the TEE env is its only source); config-init refuses it")
    for key in PASS_FRAGMENT_KEYS:
        if any(key in line for line in lines):
            errors.append(f"ROUTER_BACKEND_MODELS_YAML_B64: must not set {key} (the measured template sets it); config-init refuses it")
    if check_sealed_routes and any("ehbp_upstream_url" in line and not SEALED_ROUTE_LINE.match(line) for line in lines):
        errors.append("ROUTER_BACKEND_MODELS_YAML_B64: every ehbp_upstream_url must be http://127.0.0.1:18443; config-init refuses it")
    return errors


# ---- Port of the deploy tooling's env-file reader ---------------------------
#
# `phala deploy -e <file>` (phala CLI 1.3.x) reads the env file with the
# dotenv v16 `parse()` function: one global, multiline regex over the whole
# text, then trimming, unquoting and, for double-quoted values, \n and \r
# expansion. dotenv_parse() mirrors it, including JavaScript's regex
# semantics, which differ from Python's: `\s` is JavaScript's whitespace set
# (U+FEFF included), `\w` is ASCII, and with the m flag `^`/`$` also match at
# \r, U+2028 and U+2029, which `.` does not cross.
_JS_WS = "\t\n\x0b\x0c\r \u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"
_JS_LT = "\n\r\u2028\u2029"
_JS_BOL = f"(?:\\A|(?<=[{_JS_LT}]))"
_JS_EOL = f"(?=[{_JS_LT}]|\\Z)"
_JS_WS_CHARS = _JS_WS.replace("\u2000-\u200a", "".join(map(chr, range(0x2000, 0x200b))))
_S = f"[{_JS_WS}]"
_DOTENV_LINE_RE = re.compile(
    f"{_JS_BOL}{_S}*(?:export{_S}+)?([A-Za-z0-9_.-]+)(?:{_S}*={_S}*?|:{_S}+?)"
    f"({_S}*'(?:\\\\'|[^'])*'|{_S}*\"(?:\\\\\"|[^\"])*\"|{_S}*`(?:\\\\`|[^`])*`|[^#\r\n]+)?"
    f"{_S}*(?:#[^{_JS_LT}]*)?{_JS_EOL}")
_DOTENV_UNQUOTE_RE = re.compile(f"{_JS_BOL}(['\"`])([\\s\\S]*)\\1{_JS_EOL}")


def dotenv_parse(text):
    """Port of dotenv v16 parse(), as used by the phala CLI (1.3.x) to read
    the env file it deploys. Returns the key -> value mapping it delivers."""
    out = {}
    text = re.sub(r"\r\n?", "\n", text)
    for m in _DOTENV_LINE_RE.finditer(text):
        value = (m.group(2) or "").strip(_JS_WS_CHARS)  # String.prototype.trim
        quote = value[:1]
        value = _DOTENV_UNQUOTE_RE.sub(lambda q: q.group(2), value)
        if quote == '"':
            value = value.replace("\\n", "\n").replace("\\r", "\r")
        out[m.group(1)] = value
    return out


ENV_LINE_RE = re.compile(r"^\s*(?:export\s+)?[A-Za-z_][A-Za-z0-9_.-]*\s*=")
# Characters that some readers take as a line break and others do not (or
# that have no business in an env file): refused anywhere.
ENV_BAD_CHARS_RE = re.compile("[\x00-\x08\x0b-\x1f\x7f\x85\u2028\u2029\ufeff`]")


def env_syntax_errors(text):
    """The strict env-file subset every TEE env file must stay within, so the
    deploy tooling (phala's dotenv reader) and this checker read the same
    values: KEY=VALUE lines (optionally `export KEY=VALUE`), comments and
    blank lines; CRLF line ends are accepted when every line uses them. No
    `KEY: VALUE` lines, no control characters (form feed, vertical tab,
    NEL, U+2028/2029, U+FEFF, stray CR), no backticks, no quote left open at
    the end of its line (no multi-line values), no backslash in a quoted
    value and no key set twice. Finally the file must read the same under
    parse_env and under dotenv_parse (the deploy tooling's reader): the same
    keys with the same values. Errors name the line number or key only,
    never a value."""
    errors = []
    lines = text.split("\n")
    if any(l.endswith("\r") for l in lines[:-1]) and all(l.endswith("\r") for l in lines if l):
        lines = [l[:-1] if l.endswith("\r") else l for l in lines]
    seen, dups = set(), []
    for i, line in enumerate(lines, 1):
        if ENV_BAD_CHARS_RE.search(line):
            errors.append(f"line {i}: control character or backtick (refused in TEE env files)")
            continue
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        if not ENV_LINE_RE.match(line):
            errors.append(f"line {i}: not a KEY=VALUE line")
            continue
        k, v = line.split("=", 1)
        k = re.sub(r"^\s*export\s+", "", k).strip()
        v = v.strip()
        if v[:1] in ("'", '"') and v.find(v[0], 1) < 0:
            errors.append(f"line {i}: quote not closed on the same line")
        elif v[:1] in ("'", '"') and "\\" in v:
            errors.append(f"line {i}: backslash in a quoted value")
        if k in seen and k not in dups:
            dups.append(k)
        seen.add(k)
    errors += [f"{k}: duplicate key in env file" for k in dups]
    if not errors:
        strict, deployed = parse_env(text), dotenv_parse(text)
        for k in sorted(set(strict) | set(deployed)):
            if strict.get(k) != deployed.get(k):
                where = next((i for i, l in enumerate(lines, 1) if re.match(rf"^\s*(?:export\s+)?{re.escape(k)}\s*=", l)), None)
                at = f"line {where}" if where else "a line"
                errors.append(f"{at}: the deploy tooling reads {k} differently (quotes, # or escapes); "
                              "write it as a plain KEY=VALUE")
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
    errors = env_syntax_errors(env_text)
    forbidden_seen = set()
    for k, v in entries:
        if k in FORBIDDEN_TEE_ENVS and k not in forbidden_seen:
            forbidden_seen.add(k)
            errors.append(f"{k}: forbidden in TEE env files (use peer-key-init and MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE)")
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
        if name == APPATTEST_APP_ID_ENV:
            # parse_env_entries already stripped one surrounding quote pair (matching dotenv_parse).
            items = [item.strip() for item in val.split(",") if item.strip()]
            if not items or any(not APPATTEST_APP_ID_RE.fullmatch(item) for item in items):
                errors.append(f"{name}: must be a comma-separated list of <TEAMID>.<bundle.id> App IDs")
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
        val = _unquoted(env.get(name, "")).strip()
        if name not in required or not val:
            continue
        if name in SCOPED_KEYS and val in seen:
            errors.append(f"{name}: must differ from {seen[val]}")
        seen.setdefault(val, name)
    grant_val = _unquoted(env.get(GRANT_TOKEN_ENV, "")).strip()
    if GRANT_TOKEN_ENV in required and grant_val:
        for other in GRANT_TOKEN_DISTINCT_FROM:
            other_val = _unquoted(env.get(other, "")).strip()
            if other_val and grant_val == other_val:
                errors.append(f"{GRANT_TOKEN_ENV}: must differ from {other}")
    return required, errors


def main(argv):
    if len(argv) == 3 and argv[1] == "--sets-relay-ref":
        # Exit 0: a relay value is set; 1: none is; 2: the file is refused.
        with open(argv[2], encoding="utf-8", newline="") as f:
            text = f.read()
        syntax = env_syntax_errors(text)
        for e in syntax:
            print(f"check_env_file: {e}", file=sys.stderr)
        if syntax:
            return 2
        env = dotenv_parse(text)
        names = (OPTIONAL_RELAY_BASE_URLS, OPTIONAL_RELAY_BUYER_REF_SECRET)
        return 0 if any(relay_env_value(env, n).strip() for n in names) else 1
    if len(argv) >= 4 and argv[1] == "--same-relay-ref":
        texts = []
        for path in argv[2:]:
            with open(path, encoding="utf-8", newline="") as f:
                texts.append(f.read())
        fingerprint, errors = check_same_relay_ref(texts)
        for e in errors:
            print(f"check_env_file: {e}", file=sys.stderr)
        if errors:
            print("check_env_file: FAIL (relay buyer reference differs between gateways)", file=sys.stderr)
            return 1
        if fingerprint:
            print(f"check_env_file: OK (relay buyer reference secret fingerprint {fingerprint} in {len(texts)} env files)")
        else:
            print(f"check_env_file: OK (no relay buyer reference secret in {len(texts)} env files)")
        return 0
    if len(argv) != 3:
        print(__doc__.strip(), file=sys.stderr)
        return 2
    with open(argv[1], encoding="utf-8") as f:
        compose_text = f.read()
    with open(argv[2], encoding="utf-8", newline="") as f:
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
