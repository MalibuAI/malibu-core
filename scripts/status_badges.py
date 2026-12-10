#!/usr/bin/env python3
"""Write shields.io endpoint badges for the public Malibu gateway.

Probes GET <base>/healthz and GET <base>/v1/models, reads the committed
catalog/dist/verified-models.json, and writes one shields.io endpoint JSON file
per badge into --out:

  status.json           gateway up / degraded / down
  latency.json          /healthz round-trip in ms
  verified-models.json  probe-verified catalog models (verified / active)
  models-live.json      models the live /v1/models serves

Only these derived values are published: no response bodies, headers or
version strings. Standard library only.
"""

from __future__ import annotations

import argparse
import json
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Callable

DEFAULT_BASE = "https://api.malibu.tech"
USER_AGENT = "malibu-core-status-badges"
TIMEOUT_S = 15
MAX_BODY = 4 << 20


def fetch(url: str) -> tuple[int, bytes, float]:
    """GET url; return (status, body, elapsed_ms). status 0 on network error."""
    req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT, "Accept": "application/json"})
    start = time.monotonic()
    try:
        with urllib.request.urlopen(req, timeout=TIMEOUT_S) as resp:  # noqa: S310 - fixed https URL
            body = resp.read(MAX_BODY + 1)
            status = resp.status
    except urllib.error.HTTPError as err:
        return err.code, b"", (time.monotonic() - start) * 1000
    except (urllib.error.URLError, TimeoutError, OSError):
        return 0, b"", (time.monotonic() - start) * 1000
    if len(body) > MAX_BODY:
        return 0, b"", (time.monotonic() - start) * 1000
    return status, body, (time.monotonic() - start) * 1000


def _json(body: bytes) -> Any:
    try:
        return json.loads(body)
    except (ValueError, UnicodeDecodeError):
        return None


def badge(label: str, message: str, color: str) -> dict[str, Any]:
    return {"schemaVersion": 1, "label": label, "message": message, "color": color, "cacheSeconds": 600}


def latency_color(ms: int) -> str:
    if ms < 500:
        return "brightgreen"
    if ms < 1500:
        return "yellow"
    return "orange"


def verified_counts(catalog: Any) -> tuple[int, int]:
    models = catalog.get("models") if isinstance(catalog, dict) else None
    if not isinstance(models, list):
        return 0, 0
    active = [m for m in models if isinstance(m, dict) and m.get("status") == "active"]
    verified = [
        m for m in active
        if isinstance(m.get("verification"), dict) and m["verification"].get("status") == "verified"
    ]
    return len(verified), len(active)


def live_model_count(models_doc: Any) -> int | None:
    data = models_doc.get("data") if isinstance(models_doc, dict) else None
    if not isinstance(data, list):
        return None
    return sum(1 for m in data if isinstance(m, dict) and isinstance(m.get("id"), str))


def build_badges(base: str, catalog: Any, get: Callable[[str], tuple[int, bytes, float]] = fetch) -> dict[str, dict[str, Any]]:
    base = base.rstrip("/")
    health_status, health_body, health_ms = get(base + "/healthz")
    models_status, models_body, _ = get(base + "/v1/models")

    health = _json(health_body) if health_status == 200 else None
    health_ok = isinstance(health, dict) and health.get("status") == "ok"
    live_models = live_model_count(_json(models_body)) if models_status == 200 else None
    models_ok = live_models is not None and live_models > 0

    if health_ok and models_ok:
        status = badge("api.malibu.tech", "up", "brightgreen")
    elif health_status == 0 and models_status == 0:
        status = badge("api.malibu.tech", "down", "red")
    elif health_ok or models_ok or health_status == 200:
        status = badge("api.malibu.tech", "degraded", "yellow")
    else:
        status = badge("api.malibu.tech", "down", "red")

    if health_status == 200:
        ms = int(round(health_ms))
        latency = badge("latency", f"{ms} ms", latency_color(ms))
    else:
        latency = badge("latency", "n/a", "lightgrey")

    verified, active = verified_counts(catalog)
    verified_badge = badge("probe-verified models", f"{verified}/{active}", "brightgreen" if verified else "lightgrey")
    live_badge = badge("live models", str(live_models) if live_models is not None else "n/a",
                       "blue" if models_ok else "lightgrey")
    return {
        "status.json": status,
        "latency.json": latency,
        "verified-models.json": verified_badge,
        "models-live.json": live_badge,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--base-url", default=DEFAULT_BASE)
    parser.add_argument("--catalog", default="catalog/dist/verified-models.json")
    parser.add_argument("--out", required=True)
    args = parser.parse_args(argv)
    if not args.base_url.startswith("https://"):
        print("--base-url must be https", file=sys.stderr)
        return 2
    try:
        catalog = json.loads(Path(args.catalog).read_text(encoding="utf-8"))
    except (OSError, ValueError) as err:
        print(f"cannot read catalog: {err}", file=sys.stderr)
        catalog = None
    out = Path(args.out)
    out.mkdir(parents=True, exist_ok=True)
    for name, doc in build_badges(args.base_url, catalog).items():
        (out / name).write_text(json.dumps(doc, sort_keys=True) + "\n", encoding="utf-8")
        print(f"{name}: {doc['message']}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
