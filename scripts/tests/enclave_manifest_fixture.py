"""Test fixtures for the enclave release manifest gate (scripts/ops/enclave_release_gate.mjs).

Throwaway Ed25519 keys (never the real ones), a signed manifest and deny list
served from a loopback HTTP server, and measured target documents: a dstack
guest agent Worker.Info, a tee-router attestation bundle and a raw
app_compose.json.
"""
from __future__ import annotations

import hashlib
import http.server
import json
import struct
import subprocess
import tempfile
import threading
from pathlib import Path

_NODE_KEYGEN = r"""
const crypto = require('node:crypto');
const fs = require('node:fs');
const out = process.argv[1];
for (const name of ['release', 'denylist']) {
  const { privateKey, publicKey } = crypto.generateKeyPairSync('ed25519');
  fs.writeFileSync(`${out}/${name}.pem`, privateKey.export({ format: 'pem', type: 'pkcs8' }), { mode: 0o600 });
  fs.writeFileSync(`${out}/${name}.pub`, publicKey.export({ format: 'der', type: 'spki' }).subarray(12).toString('hex'));
}
"""

_NODE_SIGN = r"""
const crypto = require('node:crypto');
const fs = require('node:fs');
const [key, file] = process.argv.slice(1);
const sig = crypto.sign(null, fs.readFileSync(file), crypto.createPrivateKey(fs.readFileSync(key)));
fs.writeFileSync(`${file}.sig`, sig);
"""

DSTACK_RUNTIME_EVENT_TYPE = 0x08000001
REFERENCE_PATH = Path(__file__).resolve().parents[2] / "sdk" / "reference" / "malibu-tee-reference.json"
REFERENCE = json.loads(REFERENCE_PATH.read_text())
APP_ID = REFERENCE["app"]["app_id"]
KEY_PROVIDER = REFERENCE["app"]["key_provider_id"]
IMAGE = REFERENCE["images"][0]
INSTANCE = "cd" * 20
MANIFEST = "malibu-enclave-releases.json"
DENYLIST = "malibu-enclave-denylist.json"
CONFINEMENT = "c0" * 32
COMPOSE_TEMPLATE = (
    "services:\n  tee-router:\n    environment:\n"
    "      TEE_ROUTER_CONFINEMENT_HASH: {conf}\n      OTHER: x\n"
)


def sign_file(key: Path, file: Path) -> None:
    subprocess.run(["node", "-e", _NODE_SIGN, str(key), str(file)], check=True)


def canonical(manifest: dict) -> bytes:
    return (json.dumps(manifest, separators=(",", ":")) + "\n").encode()


def release(compose: str, role: str = "current", conf: str = CONFINEMENT, commit: str = "1" * 40) -> dict:
    return {"compose_hash": compose, "role": role, "malibu_core_commit": commit, "confinement_hashes": [conf]}


def _event(name: str, payload_hex: str) -> dict:
    digest = hashlib.sha384(
        struct.pack("<I", DSTACK_RUNTIME_EVENT_TYPE) + b":" + name.encode() + b":" + bytes.fromhex(payload_hex)
    ).hexdigest()
    return {"imr": 3, "event_type": DSTACK_RUNTIME_EVENT_TYPE, "digest": digest, "event": name, "event_payload": payload_hex}


def event_log(compose_hash: str, instance: str = INSTANCE, app_id: str = APP_ID) -> tuple[list[dict], str]:
    kp = json.dumps({"name": "kms", "id": KEY_PROVIDER}, separators=(",", ":")).encode().hex()
    entries = [
        {"imr": 0, "event_type": 1, "digest": "11" * 48, "event": "", "event_payload": ""},
        _event("app-id", app_id),
        _event("compose-hash", compose_hash),
        _event("instance-id", instance),
        _event("key-provider", kp),
    ]
    acc = bytes(48)
    for e in entries:
        if e["imr"] == 3:
            acc = hashlib.sha384(acc + bytes.fromhex(e["digest"])).digest()
    return entries, acc.hex()


def app_compose_bytes(conf: str = CONFINEMENT, name: str = "malibu") -> bytes:
    doc = {"manifest_version": 2, "name": name, "runner": "docker-compose",
           "docker_compose_file": COMPOSE_TEMPLATE.format(conf=conf), "pre_launch_script": "#!/bin/sh\n"}
    return json.dumps(doc, indent=2).encode()


def worker_info(conf: str = CONFINEMENT, name: str = "malibu", instance: str = INSTANCE,
                app_id: str = APP_ID, mrtd: str | None = None) -> tuple[bytes, str]:
    app_compose = app_compose_bytes(conf, name)
    compose_hash = hashlib.sha256(app_compose).hexdigest()
    entries, rtmr3 = event_log(compose_hash, instance, app_id)
    tcb = {"mrtd": mrtd or IMAGE["mrtd"], "rtmr0": IMAGE["rtmr0"], "rtmr1": IMAGE["rtmr1"], "rtmr2": IMAGE["rtmr2"],
           "rtmr3": rtmr3, "compose_hash": compose_hash, "app_compose": app_compose.decode(), "event_log": entries}
    doc = {"app_id": app_id, "instance_id": instance, "compose_hash": compose_hash,
           "tcb_info": json.dumps(tcb, indent=2)}
    return json.dumps(doc).encode(), compose_hash


def phala_cvm_attestation(conf: str = CONFINEMENT, name: str = "malibu", instance: str = INSTANCE,
                          app_id: str = APP_ID, mrtd: str | None = None,
                          omit_event_log: bool = False, omit_rtmr3: bool = False,
                          omit_app_compose: bool = False, bad_rtmr3: bool = False,
                          extra_top: dict | None = None, extra_tcb: dict | None = None) -> tuple[bytes, str]:
    app_compose = app_compose_bytes(conf, name)
    compose_hash = hashlib.sha256(app_compose).hexdigest()
    entries, rtmr3 = event_log(compose_hash, instance, app_id)
    tcb: dict = {"mrtd": mrtd or IMAGE["mrtd"], "rtmr0": IMAGE["rtmr0"], "rtmr1": IMAGE["rtmr1"], "rtmr2": IMAGE["rtmr2"]}
    if not omit_rtmr3:
        tcb["rtmr3"] = ("ee" * 48) if bad_rtmr3 else rtmr3
    if not omit_app_compose:
        tcb["app_compose"] = app_compose.decode()
    if not omit_event_log:
        tcb["event_log"] = entries
    if extra_tcb:
        tcb.update(extra_tcb)
    doc: dict = {"tcb_info": tcb}
    if extra_top:
        doc.update(extra_top)
    return json.dumps(doc).encode(), compose_hash


def attestation_bundle(compose_hash: str, conf: str = CONFINEMENT, bad_rtmr: bool = False) -> bytes:
    entries, rtmr3 = event_log(compose_hash)
    quote = bytearray(48 + 584 + 64)
    quote[48 + 136:48 + 184] = bytes.fromhex(IMAGE["mrtd"])
    for i, k in enumerate(("rtmr0", "rtmr1", "rtmr2")):
        quote[48 + 328 + 48 * i:48 + 376 + 48 * i] = bytes.fromhex(IMAGE[k])
    quote[48 + 472:48 + 520] = bytes.fromhex("ee" * 48 if bad_rtmr else rtmr3)
    report_data = bytes.fromhex("aa" * 32 + conf)
    quote[48 + 520:48 + 584] = report_data
    return json.dumps({"ohttp_keys_sha256": "aa" * 32, "report_data_hex": report_data.hex(), "confinement_hash": conf,
                       "attested": True, "quote": bytes(quote).hex(), "event_log": json.dumps(entries)}).encode()


class ManifestFixture:
    """Signs files into a served directory; `files` maps URL path -> bytes overrides."""

    def __init__(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self._tmp.name)
        subprocess.run(["node", "-e", _NODE_KEYGEN, str(self.dir)], check=True)
        self.release_key = self.dir / "release.pem"
        self.deny_key = self.dir / "denylist.pem"
        self.release_pub = (self.dir / "release.pub").read_text()
        self.deny_pub = (self.dir / "denylist.pub").read_text()
        self.www = self.dir / "www" / ".well-known"
        self.www.mkdir(parents=True)
        self.extra: dict[str, bytes] = {}
        self.responses: dict[str, tuple[int, dict[str, str], bytes]] = {}
        self.missing: set[str] = set()
        self.requests: list[str] = []
        self.request_headers: list[tuple[str, dict[str, str]]] = []
        fixture = self

        class _H(http.server.BaseHTTPRequestHandler):
            def log_message(self, *_a) -> None:
                pass

            def do_GET(self) -> None:
                fixture.requests.append(self.path)
                fixture.request_headers.append((self.path, {k.lower(): v for k, v in self.headers.items()}))
                if self.path in fixture.responses:
                    status, hdrs, body = fixture.responses[self.path]
                    self.send_response(status)
                    for k, v in hdrs.items():
                        self.send_header(k, v)
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return
                body = fixture.extra.get(self.path)
                if body is None and self.path.startswith("/.well-known/") and self.path not in fixture.missing:
                    p = fixture.www / self.path.removeprefix("/.well-known/")
                    if p.is_file():
                        body = p.read_bytes()
                if body is None:
                    self.send_response(404)
                    self.end_headers()
                    return
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        self.srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _H)
        self.srv.daemon_threads = True
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.origin = f"http://127.0.0.1:{self.srv.server_port}"
        self.manifest_url = f"{self.origin}/.well-known/{MANIFEST}"
        self.publish([release("aa" * 32)])
        self.deny([])

    def env(self) -> dict[str, str]:
        return {"GATEWAY_ROLL_TEST_RELEASE_PUBKEY_HEX": self.release_pub,
                "GATEWAY_ROLL_TEST_DENYLIST_PUBKEY_HEX": self.deny_pub}

    def helper_keys(self) -> list[str]:
        return ["--test-release-pubkey-hex", self.release_pub, "--test-denylist-pubkey-hex", self.deny_pub]

    def publish(self, releases: list[dict], version: int = 5, schema: int = 1, key: Path | None = None,
                issued_at: str = "2026-12-26T12:00:00Z") -> None:
        m = {"schema_version": schema, "version": version, "issued_at": issued_at, "releases": releases}
        f = self.www / MANIFEST
        f.write_bytes(canonical(m))
        sign_file(key or self.release_key, f)

    def deny(self, revoked: list[str]) -> None:
        f = self.www / DENYLIST
        f.write_bytes(json.dumps({"version": 2, "issued_at": "2026-12-25T00:00:00Z", "revoked": revoked}).encode())
        sign_file(self.deny_key, f)

    def close(self) -> None:
        self.srv.shutdown()
        self.srv.server_close()
        self._tmp.cleanup()


# Stand-in for MalibuAI/malibu scripts/sign-enclave-releases.mjs --add-release
# (that script pins the real key; its own tests cover it).
STUB_SIGNER = r"""
import crypto from 'node:crypto';
import fs from 'node:fs';
const a = process.argv.slice(2);
const v = (f) => a[a.indexOf(f) + 1];
const out = v('--out');
const file = `${out}/malibu-enclave-releases.json`;
const m = JSON.parse(fs.readFileSync(file, 'utf8'));
const denyFile = `${out}/malibu-enclave-denylist.json`;
const revoked = fs.existsSync(denyFile) ? JSON.parse(fs.readFileSync(denyFile, 'utf8')).revoked : [];
const rest = m.releases.filter((r) => r.compose_hash !== v('--compose-hash') && !revoked.includes(r.compose_hash))
  .map((r) => ({ ...r, role: r.role === 'current' ? 'previous' : r.role }));
m.releases = [{ compose_hash: v('--compose-hash'), role: 'current', malibu_core_commit: v('--commit'),
  confinement_hashes: [v('--confinement-hash')] }, ...rest];
m.version += 1;
m.issued_at = new Date().toISOString().replace(/\.\d{3}Z$/, 'Z');
const bytes = Buffer.from(JSON.stringify(m) + '\n');
fs.writeFileSync(file, bytes);
fs.writeFileSync(`${file}.sig`, crypto.sign(null, bytes, crypto.createPrivateKey(fs.readFileSync(v('--key')))));
"""


def fake_malibu(fx: "ManifestFixture", root: Path, signer: str = STUB_SIGNER) -> Path:
    """A local MalibuAI/malibu clone whose origin URL is the GitHub one, rewritten to a local bare repo."""
    origin = root / "origin.git"
    work = root / "malibu"
    git = lambda *a, cwd=None: subprocess.run(["git", *a], cwd=cwd, check=True, capture_output=True)  # noqa: E731
    git("init", "--quiet", "--bare", "-b", "main", str(origin))
    git("init", "--quiet", "-b", "main", str(work))
    for k, v in (("user.email", "t@example.com"), ("user.name", "t"), ("commit.gpgsign", "false")):
        git("config", k, v, cwd=work)
    wk = work / "public" / ".well-known"
    wk.mkdir(parents=True)
    for name in (MANIFEST, f"{MANIFEST}.sig", DENYLIST, f"{DENYLIST}.sig"):
        if (fx.www / name).exists():
            (wk / name).write_bytes((fx.www / name).read_bytes())
    (work / "scripts").mkdir()
    (work / "scripts" / "sign-enclave-releases.mjs").write_text(signer)
    git("add", "-A", cwd=work)
    git("commit", "--quiet", "-m", "init", cwd=work)
    git("remote", "add", "origin", "https://github.com/MalibuAI/malibu.git", cwd=work)
    git("config", f"url.{origin}.insteadOf", "https://github.com/MalibuAI/malibu.git", cwd=work)
    git("push", "--quiet", "origin", "main", cwd=work)
    return origin


def publish_stubs(root: Path, verifier_rc: int = 0, signer: str = STUB_SIGNER) -> tuple[Path, str]:
    """A stub verify_app_compose.py exiting verifier_rc, and the signer pin for the stub signer."""
    verifier = root / f"verify_stub_{verifier_rc}.py"
    verifier.write_text("import sys, json\njson.load(open(sys.argv[1]))\n"
                        "assert sys.argv[2:6] == ['--target', 'prod', '--commit', sys.argv[5]]\n"
                        f"sys.exit({verifier_rc})\n")
    return verifier, f"scripts/sign-enclave-releases.mjs={hashlib.sha256(signer.encode()).hexdigest()}"
