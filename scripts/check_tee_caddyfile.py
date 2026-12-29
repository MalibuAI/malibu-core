#!/usr/bin/env python3
"""Parse the TEE Caddyfile templates with the Caddy image the compose pins.

scripts/check_tee_compose.py reads the Caddyfile template as text. This check
hands the rendered file to the real Caddy: it fills the template's @@NAME@@
placeholders with fixed example values, the way config-init fills them from
the env file, and runs `caddy adapt` in the pinned image, without network and
without any secret. A file that Caddy cannot parse fails here, before a deploy.

    python3 scripts/check_tee_caddyfile.py                  # prod and standby
    python3 scripts/check_tee_caddyfile.py --require-docker  # CI: no skip

Exit 0: every file parsed, or docker is not available and --require-docker
was not given (a line says that the check was skipped). Exit 1: a file did
not parse, or the check could not run and --require-docker was given.

`caddy adapt` checks the syntax, the snippet imports, the matchers and the
directives. It does not load certificates or open listeners, so it does not
replace a request test against a running proxy.

For the prod public Caddyfile the adapted JSON is checked too
(check_adapted_prod): it is Caddy's own reading of the file, so these facts
hold even if an edit makes check_tee_compose.py's line-based reading of the
template differ from Caddy's: the :8443 server sets strict_sni_host, every
proxy to the gateway sets X-Real-IP and X-Forwarded-For from the connection
and deletes the internal headers, every site route is scoped to a host, and
the regional site reaches the gateway only for PROD_REGIONAL_GATEWAY_PATHS.
"""
from __future__ import annotations

import argparse
import json
import re
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

import yaml

sys.path.insert(0, str(Path(__file__).resolve().parent))
from check_tee_compose import (  # noqa: E402
    PROD_GATEWAY_UPSTREAM,
    PROD_HTTPS_INTERNAL_PORT,
    PROD_PUBLIC_ADMIN_MATCHERS,
    PROD_PUBLIC_GATEWAY_PATHS,
    PROD_REGIONAL_GATEWAY_PATHS,
    PROD_REGIONAL_SITE,
)

REPO_ROOT = Path(__file__).resolve().parents[1]
DEFAULT_COMPOSES = (
    REPO_ROOT / "deploy" / "tee" / "docker-compose.prod.yaml",
    REPO_ROOT / "deploy" / "tee" / "docker-compose.standby.yaml",
)
# Example values for the placeholders config-init fills in the Caddyfile.
PLACEHOLDERS = {
    "@@TLS_DOMAIN@@": "tee-check.example.com",
    "@@UPSTREAM_ORIGIN_URL@@": "https://origin.example.com",
}
ADAPT_TIMEOUT_S = 300
PROD_COMPOSE_NAME = "docker-compose.prod.yaml"
REMOTE_HOST = ["{http.request.remote.host}"]
# The mTLS origin routes of the main site (path lists of their matchers).
PROD_ORIGIN_PATHS = (["/v1/stats/router.json", "/v1/verify/models.json"], ["/ws/provider"], ["/_relay/*"])
# The only placeholders any adapted prod Caddyfile may use. Caddy fills
# placeholders at request time, and {file.*} / {env.*} read the container's
# files and environment, so nothing else may appear in any value.
ALLOWED_PLACEHOLDERS = {"{http.request.remote.host}", "{http.reverse_proxy.upstream.hostport}"}
PLACEHOLDER_RE = re.compile(r"\{[^\s\"{}]+\}")
NOT_FOUND_BODY = '{"error":{"message":"Not Found","type":"invalid_request_error","code":"not_found"}}'
HANDLER_TYPES = {"subroute", "headers", "encode", "static_response", "reverse_proxy"}
SERVER_KEYS = {"listen", "listener_wrappers", "automatic_https", "strict_sni_host", "logs", "protocols", "routes"}
_PROXY_PROTOCOL_WRAPPER = {"fallback_policy": "REQUIRE", "timeout": 5_000_000_000, "wrapper": "proxy_protocol"}
# Every adapted server option except routes and logs, per listen address.
SERVER_OPTIONS = {
    f":{PROD_HTTPS_INTERNAL_PORT}": {
        "listen": [f":{PROD_HTTPS_INTERNAL_PORT}"], "listener_wrappers": [_PROXY_PROTOCOL_WRAPPER, {"wrapper": "tls"}],
        "automatic_https": {"disable_redirects": True}, "strict_sni_host": True, "protocols": ["h1", "h2"]},
    ":8080": {"listen": [":8080"], "listener_wrappers": [_PROXY_PROTOCOL_WRAPPER], "automatic_https": {"disable": True}},
}
MTLS = {"client_certificate_file": "/etc/caddy-mtls/client.crt",
        "client_certificate_key_file": "/etc/caddy-mtls/client.key"}
ORIGIN_REQUEST_HEADERS = {"set": {"Host": ["{http.reverse_proxy.upstream.hostport}"], "X-Forwarded-For": REMOTE_HOST,
                                  "X-Forwarded-Proto": ["https"], "X-Real-Ip": REMOTE_HOST}}
# The exact request-header ops of every proxy to the gateway: no add,
# replace or other op may touch them, so the client IP always comes from
# the connection, main and ops strip X-Malibu-Ingress, and the regional site
# always overwrites X-Malibu-Ingress with "regional".
_INTERNAL_DELETE_HEADERS = [
    "X-MacProvider-Internal-Conv", "X-MacProvider-Internal-Conv-Cache",
    "X-MacProvider-Internal-Source", "X-MacProvider-Internal-Wholesale",
]
GATEWAY_REQUEST_HEADERS = {
    "delete": [*_INTERNAL_DELETE_HEADERS, "X-Malibu-Ingress"],
    "set": {"X-Forwarded-For": REMOTE_HOST, "X-Forwarded-Proto": ["https"], "X-Real-Ip": REMOTE_HOST},
}
REGIONAL_GATEWAY_REQUEST_HEADERS = {
    "delete": list(_INTERNAL_DELETE_HEADERS),
    "set": {
        "X-Forwarded-For": REMOTE_HOST, "X-Forwarded-Proto": ["https"],
        "X-Malibu-Ingress": ["regional"], "X-Real-Ip": REMOTE_HOST,
    },
}
# The whole adapted (gateway_upstream) handler (main and ops) and
# (gateway_upstream_regional) handler (regional site only).
GATEWAY_PROXY = {
    "flush_interval": -1, "handler": "reverse_proxy", "headers": {"request": GATEWAY_REQUEST_HEADERS},
    "transport": {"keep_alive": {"idle_timeout": 90_000_000_000, "max_idle_conns_per_host": 512}, "protocol": "http",
                  "read_timeout": 1_000_000_000_000, "write_timeout": 1_000_000_000_000},
    "upstreams": [{"dial": PROD_GATEWAY_UPSTREAM}],
}
REGIONAL_GATEWAY_PROXY = {
    "flush_interval": -1, "handler": "reverse_proxy", "headers": {"request": REGIONAL_GATEWAY_REQUEST_HEADERS},
    "transport": {"keep_alive": {"idle_timeout": 90_000_000_000, "max_idle_conns_per_host": 512}, "protocol": "http",
                  "read_timeout": 1_000_000_000_000, "write_timeout": 1_000_000_000_000},
    "upstreams": [{"dial": PROD_GATEWAY_UPSTREAM}],
}


class CheckError(Exception):
    pass


def load_caddy(compose_path: Path, key: str = "caddyfile") -> tuple[str, str]:
    """One Caddyfile template and the pinned Caddy image of one compose file."""
    try:
        doc = yaml.safe_load(compose_path.read_text(encoding="utf-8"))
    except (OSError, yaml.YAMLError) as exc:
        raise CheckError(f"{compose_path.name}: cannot read: {type(exc).__name__}") from exc
    try:
        template = doc["x-malibu-templates"][key]
        image = doc["services"]["caddy"]["image"]
    except (KeyError, TypeError) as exc:
        raise CheckError(f"{compose_path.name}: no x-malibu-templates.{key} or services.caddy.image") from exc
    if not isinstance(template, str) or not isinstance(image, str):
        raise CheckError(f"{compose_path.name}: caddyfile template and caddy image must be strings")
    if "@sha256:" not in image:
        raise CheckError(f"{compose_path.name}: the caddy image is not pinned by digest")
    return template, image


def template_keys(compose_path: Path) -> list[str]:
    """Every Caddyfile template of one compose file; "caddyfile" is always one."""
    try:
        doc = yaml.safe_load(compose_path.read_text(encoding="utf-8"))
        names = {k for k in doc["x-malibu-templates"] if isinstance(k, str) and k.endswith("caddyfile")}
    except (OSError, yaml.YAMLError, KeyError, TypeError):
        names = set()
    return ["caddyfile", *sorted(names - {"caddyfile"})]


def render(template: str, label: str = "Caddyfile") -> str:
    """Fill the placeholders; like config-init, refuse a file that still has one."""
    text = template
    for name, value in PLACEHOLDERS.items():
        text = text.replace(name, value)
    if "@@" in text:
        raise CheckError(f"{label}: unrendered placeholder in Caddyfile")
    return text


def adapt(rendered: str, image: str, docker: str, label: str) -> str:
    """Run `caddy adapt` on the rendered file inside the pinned image."""
    with tempfile.TemporaryDirectory(prefix="tee-caddyfile-") as tmp:
        # The file holds example values only; the container user must read it.
        os.chmod(tmp, 0o755)
        path = Path(tmp) / "Caddyfile"
        path.write_text(rendered, encoding="utf-8")
        os.chmod(path, 0o644)
        cmd = [
            docker, "run", "--rm", "--network", "none", "--read-only", "--cap-drop", "ALL",
            # The caddy binary carries a bind-service file capability and does not
            # start without it in the bounding set.
            "--cap-add", "NET_BIND_SERVICE", "--security-opt", "no-new-privileges",
            "-v", f"{tmp}:/etc/caddy:ro", "--entrypoint", "caddy", image,
            "adapt", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile",
        ]
        try:
            proc = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                                  timeout=ADAPT_TIMEOUT_S, check=False)
        except (OSError, subprocess.TimeoutExpired) as exc:
            raise CheckError(f"{label}: could not run caddy adapt: {type(exc).__name__}") from exc
    if proc.returncode != 0:
        tail = "\n".join(proc.stderr.strip().splitlines()[-8:])
        raise CheckError(f"{label}: caddy adapt failed (exit {proc.returncode}):\n{tail}")
    return proc.stdout


def _proxies(node, chain=()):
    """Every reverse_proxy handler under node, with the route matchers on the
    way down to it: [(handler, [match, ...])]."""
    found = []
    if isinstance(node, dict):
        if node.get("handler") == "reverse_proxy":
            found.append((node, list(chain)))
        next_chain = chain + (node["match"],) if "match" in node and "handle" in node else chain
        for key, value in node.items():
            if key != "match":
                found += _proxies(value, next_chain)
    elif isinstance(node, list):
        for item in node:
            found += _proxies(item, chain)
    return found


def _strings(node):
    if isinstance(node, str):
        yield node
    elif isinstance(node, dict):
        for k, v in node.items():
            yield k
            yield from _strings(v)
    elif isinstance(node, list):
        for v in node:
            yield from _strings(v)


def _handlers(node):
    if isinstance(node, dict):
        if "handler" in node:
            yield node
        for v in node.values():
            yield from _handlers(v)
    elif isinstance(node, list):
        for v in node:
            yield from _handlers(v)


def check_adapted_content(adapted: str, label: str, allow_regional_proxy: bool = False) -> list[str]:
    """What any adapted prod Caddyfile (public or ops) may contain beyond its
    routes: no placeholder but ALLOWED_PLACEHOLDERS, admin off, only the http
    and tls apps, logs only to discard and never with credentials, only the
    known server options and handler types, the gateway and origin proxies
    exactly as committed, and 404 as the only static response."""
    try:
        doc = json.loads(adapted)
        servers = doc["apps"]["http"]["servers"]
    except (ValueError, KeyError, TypeError):
        return [f"{label}: caddy adapt output is not the expected JSON"]
    errors: list[str] = []
    bad = sorted({p for s in _strings(doc) for p in PLACEHOLDER_RE.findall(s)} - ALLOWED_PLACEHOLDERS)
    if bad or any("{$" in s for s in _strings(doc)):
        errors.append(f"{label}: adapted config uses placeholders outside {sorted(ALLOWED_PLACEHOLDERS)}: {bad}")
    if set(doc) - {"admin", "logging", "apps"} or set(doc["apps"]) - {"http", "tls"}:
        errors.append(f"{label}: adapted config may hold only admin, logging and the http and tls apps")
    if doc.get("admin") != {"disabled": True, "config": {"persist": False}}:
        errors.append(f"{label}: adapted admin endpoint must be disabled with persist off")
    logging = doc.get("logging") or {}
    if set(logging) - {"logs"}:
        errors.append(f"{label}: adapted logging may hold only logs")
    for name, log in (logging.get("logs") or {}).items():
        if set(log) - {"writer", "include", "exclude"} or (name != "default" and log.get("writer") != {"output": "discard"}) \
                or (name == "default" and set(log) - {"exclude"}):
            errors.append(f"{label}: adapted log {name!r} must write only to discard")
    for server in servers.values():
        if set(server) - SERVER_KEYS:
            errors.append(f"{label}: adapted server options outside {sorted(SERVER_KEYS)}: {sorted(set(server) - SERVER_KEYS)}")
        options = {k: v for k, v in server.items() if k not in ("routes", "logs")}
        listen = (server.get("listen") or [None])[0]
        if options != SERVER_OPTIONS.get(listen):
            errors.append(f"{label}: adapted server {listen} options must be exactly {SERVER_OPTIONS.get(listen)}")
        if set(server.get("logs") or {}) - {"logger_names", "default_logger_name"}:
            errors.append(f"{label}: adapted server logs may only name loggers (no credentials)")
    origin_dial = PLACEHOLDERS["@@UPSTREAM_ORIGIN_URL@@"].split("://", 1)[1] + ":443"
    for h in _handlers(doc):
        kind = h.get("handler")
        if kind not in HANDLER_TYPES:
            errors.append(f"{label}: adapted handler {kind!r} is not allowed")
        elif kind == "reverse_proxy":
            dials = [u.get("dial") for u in h.get("upstreams") or []]
            if dials == [PROD_GATEWAY_UPSTREAM]:
                allowed_proxies = (GATEWAY_PROXY, REGIONAL_GATEWAY_PROXY) if allow_regional_proxy else (GATEWAY_PROXY,)
                if h not in allowed_proxies:
                    errors.append(f"{label}: an adapted gateway proxy must be exactly the committed gateway_upstream")
            elif dials == [origin_dial]:
                t = h.get("transport") or {}
                if set(h) - {"flush_interval", "handler", "headers", "transport", "upstreams"} \
                        or h.get("headers") != {"request": ORIGIN_REQUEST_HEADERS} \
                        or set(t) - {"protocol", "read_timeout", "write_timeout", "tls"} or t.get("tls") != MTLS:
                    errors.append(f"{label}: an adapted origin proxy differs from the committed origin proxies")
        elif kind == "static_response":
            if h != {"handler": "static_response", "body": NOT_FOUND_BODY, "status_code": 404}:
                errors.append(f"{label}: the only adapted static response is the 404 body")
        elif kind == "headers":
            if set(h) != {"handler", "response"} or set(h["response"]) != {"set"}:
                errors.append(f"{label}: an adapted headers handler may only set response headers")
    return errors


def check_adapted_prod(adapted: str, label: str = PROD_COMPOSE_NAME) -> list[str]:
    """Facts about the prod public Caddyfile, read from `caddy adapt` output."""
    try:
        doc = json.loads(adapted)
        servers = doc["apps"]["http"]["servers"]
    except (ValueError, KeyError, TypeError):
        return [f"{label}: caddy adapt output is not the expected JSON"]
    errors: list[str] = []
    listen = f":{PROD_HTTPS_INTERNAL_PORT}"
    tls_servers = [v for v in servers.values() if isinstance(v, dict) and v.get("listen") == [listen]]
    if len(servers) != 1 or len(tls_servers) != 1:
        return [f"{label}: adapted config must hold exactly one server, on {listen}"]
    server = tls_servers[0]
    if server.get("strict_sni_host") is not True:
        errors.append(f"{label}: adapted :{PROD_HTTPS_INTERNAL_PORT} server must set strict_sni_host")
    routes = server.get("routes") or []
    regional_host = PROD_REGIONAL_SITE.split(":")[0]
    regional = []
    for route in routes:
        match = route.get("match")
        hosts = [m.get("host") for m in match] if isinstance(match, list) else []
        if not hosts or any(not isinstance(h, list) or len(h) != 1 for h in hosts) or len(match) != 1 \
                or set(match[0]) != {"host"}:
            errors.append(f"{label}: adapted site route without a single-host matcher: {match!r}")
            continue
        if hosts[0] == [regional_host]:
            regional.append(route)
    # Every proxy anywhere in the config (error routes included) goes to the
    # gateway or the origin, by exactly these dial strings.
    origin_dial = PLACEHOLDERS["@@UPSTREAM_ORIGIN_URL@@"].split("://", 1)[1] + ":443"
    for handler, _ in _proxies(doc):
        dials = [u.get("dial") for u in handler.get("upstreams") or []]
        if dials not in ([PROD_GATEWAY_UPSTREAM], [origin_dial]) or handler.get("dynamic_upstreams"):
            errors.append(f"{label}: an adapted proxy dials {dials!r}; only {PROD_GATEWAY_UPSTREAM} or the origin "
                          "are allowed")
    for handler, chain in _proxies(doc):
        upstreams = [u.get("dial") for u in handler.get("upstreams") or []]
        if upstreams != [PROD_GATEWAY_UPSTREAM]:
            continue
        is_regional = any(m == [{"host": [regional_host]}] for m in chain)
        if is_regional:
            if (handler.get("headers") or {}) != {"request": REGIONAL_GATEWAY_REQUEST_HEADERS}:
                errors.append(f"{label}: an adapted regional gateway proxy's request headers must be exactly "
                              f"{REGIONAL_GATEWAY_REQUEST_HEADERS} (X-Malibu-Ingress=regional and client IP from connection)")
        else:
            if (handler.get("headers") or {}) != {"request": GATEWAY_REQUEST_HEADERS}:
                errors.append(f"{label}: an adapted gateway proxy's request headers must be exactly "
                              f"{GATEWAY_REQUEST_HEADERS} (X-Real-IP and X-Forwarded-For from the connection, X-Malibu-Ingress stripped)")
    want_tls = {"automation": {"policies": [{
        "subjects": [PLACEHOLDERS["@@TLS_DOMAIN@@"], regional_host],
        "issuers": [{"challenges": {"http": {"disabled": True}, "tls-alpn": {"alternate_port": PROD_HTTPS_INTERNAL_PORT}},
                     "module": "acme"}]}]}}
    if doc["apps"].get("tls") != want_tls:
        errors.append(f"{label}: adapted tls app must be exactly {want_tls}")
    if len(regional) != 1:
        errors.append(f"{label}: adapted config must hold exactly one {regional_host} route, found {len(regional)}")
        return errors
    # Each site reaches each upstream under exactly these matcher chains.
    gw_main = [[{"path": PROD_PUBLIC_GATEWAY_PATHS}]]
    for lines in PROD_PUBLIC_ADMIN_MATCHERS.values():
        gw_main.append([{line[0]: line[1:] for line in lines}])
    want = {
        "main": sorted([json.dumps([[PROD_GATEWAY_UPSTREAM], [m]], sort_keys=True) for m in gw_main]
                       + [json.dumps([[origin_dial], [[{"path": p}]]], sort_keys=True) for p in PROD_ORIGIN_PATHS]),
        "regional": [json.dumps([[PROD_GATEWAY_UPSTREAM], [[{"path": PROD_REGIONAL_GATEWAY_PATHS}]]], sort_keys=True)],
    }
    def pairs(nodes):
        return sorted(json.dumps([[u.get("dial") for u in h.get("upstreams") or []], c], sort_keys=True)
                      for node in nodes for h, c in _proxies(node.get("handle")))

    got = {"main": pairs([r for r in routes if r not in regional]), "regional": pairs(regional)}
    for site in ("main", "regional"):
        if got[site] != want[site]:
            errors.append(f"{label}: adapted {site} site proxies (upstream, matchers) must be exactly {want[site]}, "
                          f"found {got[site]}")
    if len(_proxies(doc)) != len(want["main"]) + len(want["regional"]):
        errors.append(f"{label}: adapted config holds proxies outside the two sites")
    proxies = _proxies(regional[0]["handle"])
    if not proxies:
        errors.append(f"{label}: adapted {regional_host} route never reaches the gateway")
    for handler, chain in proxies:
        if [u.get("dial") for u in handler.get("upstreams") or []] != [PROD_GATEWAY_UPSTREAM]:
            errors.append(f"{label}: adapted {regional_host} route proxies somewhere other than the gateway")
        if chain != [[{"path": PROD_REGIONAL_GATEWAY_PATHS}]]:
            errors.append(f"{label}: adapted {regional_host} route reaches the gateway under {chain!r}, not "
                          "exactly the PROD_REGIONAL_GATEWAY_PATHS path matcher")
    return errors


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--compose", action="append", type=Path, default=None,
                        help="Compose file to check (repeatable; default: prod and standby)")
    parser.add_argument("--docker", default="docker", help="Docker CLI executable (default: docker)")
    parser.add_argument("--require-docker", action="store_true",
                        help="Fail instead of skipping when docker is not available")
    args = parser.parse_args(argv)
    composes = args.compose or list(DEFAULT_COMPOSES)

    try:
        rendered = []
        for compose in composes:
            for key in template_keys(compose):
                template, image = load_caddy(compose, key)
                name = compose.name if key == "caddyfile" else f"{compose.name} ({key})"
                rendered.append((name, render(template, name), image))
    except CheckError as exc:
        print(f"check_tee_caddyfile: {exc}", file=sys.stderr)
        return 1

    docker = shutil.which(args.docker)
    if docker is None:
        if args.require_docker:
            print(f"check_tee_caddyfile: {args.docker} not found and --require-docker was given", file=sys.stderr)
            return 1
        print(f"check_tee_caddyfile: SKIPPED, {args.docker} not found; the Caddyfile was not parsed by Caddy")
        return 0

    failed = False
    for name, text, image in rendered:
        try:
            adapted = adapt(text, image, docker, name)
        except CheckError as exc:
            print(f"check_tee_caddyfile: {exc}", file=sys.stderr)
            failed = True
            continue
        print(f"check_tee_caddyfile: {name}: parsed by {image.split('@', 1)[0]}")
        prod_file = name.startswith(PROD_COMPOSE_NAME) or PROD_REGIONAL_SITE in text
        is_public_prod = name == PROD_COMPOSE_NAME or PROD_REGIONAL_SITE in text
        errs = check_adapted_content(adapted, name, allow_regional_proxy=is_public_prod) if prod_file else []
        if is_public_prod:
            errs += check_adapted_prod(adapted, name)
        if errs:
            for err in errs:
                print(f"check_tee_caddyfile: {err}", file=sys.stderr)
                failed = True
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
