#!/usr/bin/env node
/**
 * Enclave release manifest gate and publisher for scripts/ops/gateway-roll.sh.
 *
 * Pinned Malibu apps refuse an enclave whose compose_hash (RTMR3 compose-hash
 * event) and confinement hash (last 32 bytes of the TDX report data) are not
 * listed in the signed manifest
 *   https://malibu.tech/.well-known/malibu-enclave-releases.json (+ .sig),
 * that the signed deny list revokes, or whose app-id, KMS key-provider id or
 * dstack image (MRTD, RTMR0-2) differ from sdk/reference/malibu-tee-reference.json.
 *
 *   check    Measure the target; check it against --reference; fetch and verify
 *            the deny list (pinned key); fetch and verify the manifest (pinned
 *            key, the app's own rules); exit 0 only when listed.
 *   publish  check; when the target is not listed: run deploy/tee/verify_app_compose.py
 *            on the measured app_compose for --commit (a reviewed main commit),
 *            then sign manifest v(N+1) in a temporary worktree of a local
 *            MalibuAI/malibu checkout with its pinned scripts/sign-enclave-releases.mjs
 *            --add-release, push a branch, open a PR (never merged here) and
 *            poll the live manifest until it serves that version (bounded).
 *
 * Target sources (exactly one):
 *   --target-url URL     GET; the body is a dstack guest agent Worker.Info
 *                        (/prpc/Worker.Info: compose_hash = sha256(tcb_info.app_compose),
 *                        confinement = the TEE_ROUTER_CONFINEMENT_HASH of its
 *                        docker_compose_file), a tee-router /v1/ehbp/attestation
 *                        bundle (RTMR3 replay equal to the quote's; confinement =
 *                        report data tail), or a raw app_compose.json.
 *   --target-phala-cvm ID
 *                        GET https://cloud-api.phala.com/api/v1/cvms/<id>/attestation
 *                        with X-API-Key from PHALA_CLOUD_API_KEY or
 *                        ~/.phala-cloud/credentials.json; tcb_info is an object.
 *   --target-file PATH   the same documents, saved byte for byte.
 *   --target-compose-hash HEX (check only) with --target-confinement-hash HEX or
 *                        --confinement-from-compose PATH.
 * --expect-instance-id HEX binds the document to one CVM (its dstack instance id).
 *
 * A deploy-safety check on the operator's own instance, not a trust decision:
 * the TDX quote signature is not verified here (the apps verify it). Both
 * guest-agent Worker.Info and Phala Cloud API CVM attestation rely on TLS to
 * the respective endpoint plus RTMR3 event-log replay, instance-id binding,
 * and reference identity checks; in the Phala Cloud API response, top-level
 * compose_hash, app_id, and instance_id may be omitted and are derived from
 * sha256(tcb_info.app_compose) and the RTMR3-replayed event_log (any present
 * top-level fields are still cross-checked). Neither path signs unreviewed
 * code: publish relies on verify_app_compose.py to tie the measured
 * app_compose to the reviewed commit on main, while pinned client apps still
 * verify the hardware TDX quote signature at runtime.
 *
 * Exit codes: 0 listed (or published and live), 1 internal error, 2 usage, 3 manifest fetch or
 * verify failure, 10 not listed, 11 revoked, 12 publish failed or not live in
 * time, 13 deny list fetch or verify failure, 14 target measurement failed or
 * not bound, 15 app/KMS/image identity differs from the reference (an app
 * update, not a manifest bump). The signing key path comes from
 * MALIBU_RELEASE_SIGNING_KEY_FILE only and is never printed.
 */
import crypto from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import https from 'node:https';
import os from 'node:os';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';

/** Same key as MalibuAI/malibu scripts/sign-enclave-releases.mjs PINNED_PUBLIC_KEY_HEX. */
export const RELEASE_PUBLIC_KEY_HEX = '966402915431ac02a93f58a7ad8020b4820e293a473006412c7a06ae307a8e60';
/** Same key as MalibuAI/malibu scripts/sign-enclave-denylist.mjs PINNED_PUBLIC_KEY_HEX. */
export const DENYLIST_PUBLIC_KEY_HEX = 'd6a4a97b15bee4f3e7a723e5dc6f1dc757070739905325576b542f2f6140f00a';
export const DEFAULT_MANIFEST_URL = 'https://malibu.tech/.well-known/malibu-enclave-releases.json';
export const DEFAULT_PHALA_API_URL = 'https://cloud-api.phala.com';
export const PHALA_API_VERSION = '2026-11-11';
export const MANIFEST_NAME = 'malibu-enclave-releases.json';
export const DENYLIST_NAME = 'malibu-enclave-denylist.json';
export const SCHEMA_VERSION = 1;
export const EXIT = Object.freeze({ OK: 0, INTERNAL: 1, USAGE: 2, VERIFY: 3, UNLISTED: 10, REVOKED: 11, PUBLISH: 12, DENYLIST: 13, TARGET: 14, IDENTITY: 15 });
/** Accepted manifest hosts; http:// to loopback is accepted for tests only. */
const MANIFEST_HOSTS = new Set(['malibu.tech']);
/** Accepted Phala Cloud API hosts; http:// to loopback is accepted for tests only. */
const PHALA_API_HOSTS = new Set(['cloud-api.phala.com']);
const MAX_CREDENTIALS_BYTES = 64 * 1024;
const CVM_UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const CVM_PREFIX_RE = /^cvm_[A-Za-z0-9_-]{4,64}$/;
/**
 * sha256 of the MalibuAI/malibu signing scripts that publish may run with the
 * release key. A change to either script there needs a reviewed bump here.
 */
export const SIGNER_SHA256 = Object.freeze({
  'scripts/sign-enclave-releases.mjs': '4597b4eacac3c82b2cb7679be339eec26fdaec246f10d46e0ff60a8343700b84',
  'scripts/sign-enclave-denylist.mjs': '17e07d75aa96c24e640759797a2aa390aa99124527cf329dfa12526c242ad93f',
});
const CLOCK_SKEW_MS = 5 * 60 * 1000;

const MAX_DOC_BYTES = 1 << 20;
const MAX_ATTESTATION_BYTES = 1 << 20;
const MEASUREMENT_BYTES = 48;
const QUOTE_HEADER_BYTES = 48;
const MRTD_OFFSET = QUOTE_HEADER_BYTES + 136;
const RTMR0_OFFSET = QUOTE_HEADER_BYTES + 328;
const RTMR3_OFFSET = RTMR0_OFFSET + 144;
const REPORT_DATA_OFFSET = QUOTE_HEADER_BYTES + 520;
const DSTACK_RUNTIME_EVENT_TYPE = 0x08000001;
const MAX_EVENT_LOG_ENTRIES = 2048;
const SPKI_ED25519_PREFIX = Buffer.from('302a300506032b6570032100', 'hex');
const HEX64 = /^[0-9a-f]{64}$/;
const HEX40 = /^[0-9a-f]{40}$/;
const HEX96 = /^[0-9a-f]{96}$/;
const DIGEST_RE = /^[^@\s]+@sha256:[0-9a-fA-F]{64}$/;
const ZERO64 = '0'.repeat(64);

export class GateError extends Error {
  constructor(code, message, { fatal = false } = {}) {
    super(message);
    this.code = code;
    this.fatal = fatal;
  }
}

const fail = (code, msg) => { throw new GateError(code, msg); };

export function publicKeyFromHex(hex) {
  if (typeof hex !== 'string' || !HEX64.test(hex)) fail(EXIT.USAGE, 'public key must be 64 lowercase hex');
  return crypto.createPublicKey({ key: Buffer.concat([SPKI_ED25519_PREFIX, Buffer.from(hex, 'hex')]), format: 'der', type: 'spki' });
}

/** JSON.parse that also rejects duplicate object keys at any depth and a BOM. */
export function parseJsonStrict(text) {
  if (typeof text !== 'string') throw new Error('JSON input must be a string');
  if (text.charCodeAt(0) === 0xfeff) throw new Error('JSON input must not start with a BOM');
  const parsed = JSON.parse(text);
  let i = 0;
  const n = text.length;
  const ws = () => { while (i < n && ' \t\n\r'.includes(text[i])) i++; };
  const str = () => {
    const start = i;
    i++;
    while (i < n) {
      if (text[i] === '\\') i += 2;
      else if (text[i] === '"') { i++; return JSON.parse(text.slice(start, i)); }
      else i++;
    }
    throw new Error('unterminated string');
  };
  const val = () => {
    ws();
    const c = text[i];
    if (c === '{') {
      i++; ws();
      const keys = new Set();
      if (text[i] === '}') { i++; return; }
      for (;;) {
        ws();
        const k = str();
        if (keys.has(k)) throw new Error(`duplicate JSON key "${k}"`);
        keys.add(k);
        ws(); i++; // ':'
        val(); ws();
        if (text[i++] === '}') return;
      }
    } else if (c === '[') {
      i++; ws();
      if (text[i] === ']') { i++; return; }
      for (;;) {
        val(); ws();
        if (text[i++] === ']') return;
      }
    } else if (c === '"') {
      str();
    } else {
      while (i < n && !',}] \t\n\r'.includes(text[i])) i++;
    }
  };
  val();
  return parsed;
}

const isObj = (v) => v !== null && typeof v === 'object' && !Array.isArray(v);
const lowerHex = (v, re) => (typeof v === 'string' && re.test(v.toLowerCase()) ? v.toLowerCase() : null);

function isLoopbackHost(host) {
  const h = host.replace(/^\[|\]$/g, '').toLowerCase();
  return h === '127.0.0.1' || h === 'localhost' || h === '::1';
}

/** https://, or http:// to a loopback host (tests); no userinfo, no fragment. */
export function checkUrl(label, raw, { hosts = null } = {}) {
  let u;
  try {
    u = new URL(raw);
  } catch {
    fail(EXIT.USAGE, `${label} is not a valid URL`);
  }
  if (/[\s\\]/.test(raw) || u.username || u.password || u.hash) fail(EXIT.USAGE, `${label} must not contain whitespace, backslashes, userinfo or a fragment`);
  if (u.protocol === 'https:') {
    if (hosts && !hosts.has(u.hostname.toLowerCase())) fail(EXIT.USAGE, `${label} must be on ${[...hosts].join(', ')}`);
    return u;
  }
  if (u.protocol === 'http:' && isLoopbackHost(u.hostname)) return u;
  fail(EXIT.USAGE, `${label} must use https:// (http:// only for loopback)`);
}

/** GET with a size cap and wall-clock timeout; no redirects; 200 only. */
export function httpGet(url, { maxBytes = MAX_DOC_BYTES, timeoutMs = 20000, headers = {} } = {}) {
  const u = url instanceof URL ? url : new URL(url);
  const mod = u.protocol === 'https:' ? https : http;
  const reqHeaders = {
    'Cache-Control': 'no-cache',
    Pragma: 'no-cache',
    Accept: '*/*',
    'User-Agent': 'malibu-enclave-release-gate',
    ...headers,
  };
  return new Promise((resolve, reject) => {
    let settled = false;
    let req;
    const settle = (fn, val) => {
      if (settled) return;
      settled = true;
      clearTimeout(deadline);
      fn(val);
    };
    const deadline = setTimeout(() => {
      if (req) req.destroy(new Error('timeout'));
      settle(reject, new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} failed: timed out`));
    }, timeoutMs);
    try {
      req = mod.get(u, { headers: reqHeaders, timeout: timeoutMs }, (res) => {
        if (res.statusCode !== 200) {
          const status = res.statusCode;
          res.on('error', () => {});
          res.destroy();
          req.destroy();
          if (status >= 300 && status < 400) {
            settle(reject, new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} returned HTTP ${status} (redirects are refused)`));
            return;
          }
          settle(reject, new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} returned HTTP ${status}`));
          return;
        }
        const chunks = [];
        let total = 0;
        res.on('data', (c) => {
          total += c.length;
          if (total > maxBytes) {
            res.destroy();
            req.destroy();
            settle(reject, new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} exceeds ${maxBytes} bytes`));
            return;
          }
          chunks.push(c);
        });
        res.on('end', () => settle(resolve, Buffer.concat(chunks)));
        res.on('error', () => {
          req.destroy();
          settle(reject, new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} failed while reading`));
        });
      });
    } catch {
      settle(reject, new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} failed: invalid request`));
      return;
    }
    req.on('timeout', () => req.destroy(new Error('timeout')));
    req.on('error', (e) => settle(reject, new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} failed: ${e.message === 'timeout' ? 'timed out' : (e.code || 'network error')}`)));
  });
}

function readFileBounded(label, p, maxBytes) {
  let fd;
  try {
    fd = fs.openSync(p, fs.constants.O_RDONLY | (fs.constants.O_NOFOLLOW ?? 0));
    const st = fs.fstatSync(fd);
    if (!st.isFile()) fail(EXIT.USAGE, `${label} must be a regular file`);
    if (st.size > maxBytes) fail(EXIT.VERIFY, `${label} exceeds ${maxBytes} bytes`);
    return fs.readFileSync(fd);
  } catch (e) {
    if (e instanceof GateError) throw e;
    fail(EXIT.USAGE, `${label} could not be read (regular, non-symlink file required)`);
  } finally {
    if (fd !== undefined) fs.closeSync(fd);
  }
}

// --- manifest and deny list ------------------------------------------------

function strictIsoMs(v) {
  if (typeof v !== 'string' || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$/.test(v)) return NaN;
  const ms = Date.parse(v);
  if (Number.isNaN(ms) || new Date(ms).toISOString().replace(/\.\d{3}Z$/, 'Z') !== v) return NaN;
  return ms;
}

/**
 * Verifies manifest bytes + signature with the rules of the app's
 * SignedReleaseList.verified (malibu-ios App/Core/ReleaseList.swift); returns
 * the parsed manifest. `now` drives the 5-minute issued_at skew check.
 */
export function verifyManifest(bytes, sig, publicKey, { now = Date.now() } = {}) {
  if (bytes.length > MAX_DOC_BYTES) fail(EXIT.VERIFY, 'manifest is too large');
  if (!Buffer.isBuffer(sig) || sig.length !== 64) fail(EXIT.VERIFY, 'manifest signature must be exactly 64 bytes');
  if (!crypto.verify(null, bytes, publicKey, sig)) fail(EXIT.VERIFY, 'manifest signature does not verify under the pinned release-manifest key');
  let m;
  try {
    m = parseJsonStrict(bytes.toString('utf8'));
  } catch (e) {
    fail(EXIT.VERIFY, `manifest is not strict JSON: ${e.message}`);
  }
  if (!isObj(m)) fail(EXIT.VERIFY, 'manifest must be a JSON object');
  if (m.schema_version !== SCHEMA_VERSION) fail(EXIT.VERIFY, `manifest schema_version must be ${SCHEMA_VERSION}`);
  if (!Number.isSafeInteger(m.version) || m.version < 1) fail(EXIT.VERIFY, 'manifest version must be a positive integer');
  const issued = strictIsoMs(m.issued_at);
  if (Number.isNaN(issued)) fail(EXIT.VERIFY, 'manifest issued_at is not a valid ISO 8601 UTC time');
  if (issued > now + CLOCK_SKEW_MS) fail(EXIT.VERIFY, 'manifest issued_at is more than 5 minutes in the future (apps reject it)');
  if (!Array.isArray(m.releases) || m.releases.length === 0) fail(EXIT.VERIFY, 'manifest releases must be a non-empty array');
  let current = 0;
  const seen = new Set();
  const releases = m.releases.map((r, idx) => {
    if (!isObj(r)) fail(EXIT.VERIFY, `manifest releases[${idx}] must be an object`);
    const compose = lowerHex(r.compose_hash, HEX64);
    if (!compose || compose === ZERO64) fail(EXIT.VERIFY, `manifest releases[${idx}].compose_hash is malformed`);
    if (seen.has(compose)) fail(EXIT.VERIFY, `manifest lists compose_hash ${compose} twice`);
    seen.add(compose);
    const commit = lowerHex(r.malibu_core_commit, HEX40);
    if (!commit || commit === '0'.repeat(40)) fail(EXIT.VERIFY, `manifest releases[${idx}].malibu_core_commit is malformed`);
    if (!['current', 'previous', 'next'].includes(r.role)) fail(EXIT.VERIFY, `manifest releases[${idx}].role is malformed`);
    if (r.role === 'current') current++;
    if (!Array.isArray(r.confinement_hashes) || r.confinement_hashes.length === 0) fail(EXIT.VERIFY, `manifest releases[${idx}].confinement_hashes must be non-empty`);
    const conf = r.confinement_hashes.map((h) => {
      const v = lowerHex(h, HEX64);
      if (!v || v === ZERO64) fail(EXIT.VERIFY, `manifest releases[${idx}].confinement_hashes is malformed`);
      return v;
    });
    if (r.image_digests !== undefined && (!Array.isArray(r.image_digests) || r.image_digests.length === 0
        || !r.image_digests.every((d) => typeof d === 'string' && DIGEST_RE.test(d) && !d.toLowerCase().endsWith(`sha256:${ZERO64}`)))) {
      fail(EXIT.VERIFY, `manifest releases[${idx}].image_digests is malformed`);
    }
    return { compose_hash: compose, role: r.role, malibu_core_commit: commit, confinement_hashes: conf };
  });
  if (current !== 1) fail(EXIT.VERIFY, 'manifest must have exactly one current release');
  return { version: m.version, issued_at: m.issued_at, releases };
}

export function verifyDenyListDoc(bytes, sig, publicKey) {
  if (!Buffer.isBuffer(sig) || sig.length !== 64) fail(EXIT.DENYLIST, 'deny list signature must be exactly 64 bytes');
  if (!crypto.verify(null, bytes, publicKey, sig)) fail(EXIT.DENYLIST, 'deny list signature does not verify under the pinned deny-list key');
  let d;
  try {
    d = parseJsonStrict(bytes.toString('utf8'));
  } catch (e) {
    fail(EXIT.DENYLIST, `deny list is not strict JSON: ${e.message}`);
  }
  if (!isObj(d) || !Array.isArray(d.revoked)) fail(EXIT.DENYLIST, 'deny list must have a revoked array');
  if (!Number.isSafeInteger(d.version) || d.version < 1) fail(EXIT.DENYLIST, 'deny list version must be a positive integer');
  const issued = strictIsoMs(d.issued_at);
  if (Number.isNaN(issued)) fail(EXIT.DENYLIST, 'deny list issued_at is not a valid ISO 8601 UTC time');
  const revoked = new Set(d.revoked.map((h) => {
    const v = lowerHex(h, HEX64);
    if (!v) fail(EXIT.DENYLIST, 'deny list revoked entries must be 64 hex');
    return v;
  }));
  return { version: d.version, issued_at: d.issued_at, revoked };
}

export function verifyDenyList(bytes, sig, publicKey) {
  return verifyDenyListDoc(bytes, sig, publicKey).revoked;
}

export function siblingUrl(manifestUrl, suffixOrName, replaceName = false) {
  const u = new URL(manifestUrl);
  if (replaceName) u.pathname = u.pathname.replace(/[^/]*$/, suffixOrName);
  else u.pathname += suffixOrName;
  return u;
}

export async function fetchManifest(manifestUrl, publicKey, opts) {
  const bytes = await httpGet(manifestUrl, opts);
  const sig = await httpGet(siblingUrl(manifestUrl, '.sig'), { ...opts, maxBytes: 64 });
  return verifyManifest(bytes, sig, publicKey);
}

export async function fetchDenyListDoc(manifestUrl, publicKey, opts) {
  try {
    const url = siblingUrl(manifestUrl, DENYLIST_NAME, true);
    const bytes = await httpGet(url, opts);
    const sig = await httpGet(siblingUrl(url, '.sig'), { ...opts, maxBytes: 64 });
    return verifyDenyListDoc(bytes, sig, publicKey);
  } catch (e) {
    if (e instanceof GateError && e.code === EXIT.VERIFY) throw new GateError(EXIT.DENYLIST, `deny list: ${e.message}`);
    throw e;
  }
}

export async function fetchDenyList(manifestUrl, publicKey, opts) {
  return (await fetchDenyListDoc(manifestUrl, publicKey, opts)).revoked;
}

// --- target measurement ----------------------------------------------------

function sha384(buf) {
  return crypto.createHash('sha384').update(buf).digest();
}

const tfail = (msg) => fail(EXIT.TARGET, msg);

/** Decodes a dstack key-provider payload (hex of {"name":"kms","id":"<hex>"}) to its id, or ''. */
function keyProviderId(payloadHex) {
  try {
    const obj = parseJsonStrict(Buffer.from(payloadHex, 'hex').toString('utf8'));
    return isObj(obj) && obj.name === 'kms' && typeof obj.id === 'string' && /^[0-9a-f]+$/.test(obj.id) ? obj.id : '';
  } catch {
    return '';
  }
}

/**
 * Replays the RTMR3 entries of a dstack event log (each RTMR3 digest must be
 * SHA-384(event_type LE32 ":" event ":" payload)); returns the replayed RTMR3,
 * the single compose-hash payload and the app-id / key-provider / instance-id
 * values (each '' unless exactly one such event exists).
 */
export function replayRtmr3(eventLog) {
  let entries = eventLog;
  if (typeof entries === 'string') {
    try {
      entries = parseJsonStrict(entries);
    } catch {
      tfail('event_log is not valid strict JSON');
    }
  }
  if (!Array.isArray(entries) || entries.length === 0 || entries.length > MAX_EVENT_LOG_ENTRIES) tfail('event_log must be a non-empty array');
  let acc = Buffer.alloc(MEASUREMENT_BYTES);
  const found = { 'compose-hash': [], 'app-id': [], 'key-provider': [], 'instance-id': [] };
  for (let i = 0; i < entries.length; i++) {
    const e = entries[i];
    if (!isObj(e) || !Number.isInteger(e.imr) || e.imr < 0 || e.imr > 3) tfail(`event_log[${i}] is malformed`);
    if (e.imr !== 3) continue;
    const digest = typeof e.digest === 'string' && /^[0-9a-fA-F]{96}$/.test(e.digest) ? Buffer.from(e.digest, 'hex') : null;
    if (!digest) tfail(`event_log[${i}].digest must be 96 hex`);
    if (e.event_type !== DSTACK_RUNTIME_EVENT_TYPE) tfail(`event_log[${i}] RTMR3 event_type must be ${DSTACK_RUNTIME_EVENT_TYPE}`);
    const name = typeof e.event === 'string' ? e.event : '';
    const payload = typeof e.event_payload === 'string' ? e.event_payload.trim().toLowerCase() : '';
    if (payload.length % 2 !== 0 || !/^[0-9a-f]*$/.test(payload)) tfail(`event_log[${i}] RTMR3 event_payload must be hex`);
    const type = Buffer.alloc(4);
    type.writeUInt32LE(e.event_type);
    const expected = sha384(Buffer.concat([type, Buffer.from(':'), Buffer.from(name, 'utf8'), Buffer.from(':'), Buffer.from(payload, 'hex')]));
    if (!crypto.timingSafeEqual(expected, digest)) tfail(`event_log[${i}] RTMR3 digest does not match its event`);
    acc = sha384(Buffer.concat([acc, digest]));
    if (Object.hasOwn(found, name)) found[name].push(payload);
  }
  if (found['compose-hash'].length !== 1) tfail(`RTMR3 must contain exactly one compose-hash event (found ${found['compose-hash'].length})`);
  const composeHash = found['compose-hash'][0];
  if (!HEX64.test(composeHash)) tfail('compose-hash event payload must be 64 hex');
  const one = (k) => (found[k].length === 1 ? found[k][0] : '');
  return {
    rtmr3: acc.toString('hex'),
    composeHash,
    appId: one('app-id'),
    keyProviderId: one('key-provider') ? keyProviderId(one('key-provider')) : '',
    instanceId: one('instance-id'),
  };
}

/** The single TEE_ROUTER_CONFINEMENT_HASH value in a compose file's text (comment lines ignored). */
export function confinementFromComposeText(text) {
  const found = new Set();
  for (const raw of String(text).split('\n')) {
    const line = raw.replace(/\r$/, '');
    if (/^\s*#/.test(line)) continue;
    const m = /^\s*-?\s*TEE_ROUTER_CONFINEMENT_HASH\s*[:=]\s*["']?([0-9a-fA-F]{64})["']?\s*$/.exec(line);
    if (m) found.add(m[1].toLowerCase());
    else if (/TEE_ROUTER_CONFINEMENT_HASH\s*[:=]/.test(line)) tfail('compose has a TEE_ROUTER_CONFINEMENT_HASH that is not a literal 64-hex value');
  }
  if (found.size !== 1) tfail(`compose must set exactly one TEE_ROUTER_CONFINEMENT_HASH (found ${found.size})`);
  const [v] = found;
  if (v === ZERO64) tfail('TEE_ROUTER_CONFINEMENT_HASH must not be all zeros');
  return v;
}

function measureAppCompose(appComposeBytes, source) {
  let doc;
  try {
    doc = parseJsonStrict(appComposeBytes.toString('utf8'));
  } catch (e) {
    tfail(`${source}: app_compose is not strict JSON: ${e.message}`);
  }
  if (!isObj(doc) || typeof doc.docker_compose_file !== 'string') tfail(`${source}: app_compose has no docker_compose_file`);
  return {
    composeHash: crypto.createHash('sha256').update(appComposeBytes).digest('hex'),
    confinementHash: confinementFromComposeText(doc.docker_compose_file),
    source,
    appCompose: appComposeBytes,
  };
}

/** Reads sdk/reference/malibu-tee-reference.json: app_id, key_provider_id, images[]. */
export function readReference(p) {
  let ref;
  try {
    ref = parseJsonStrict(readFileBounded('--reference', p, MAX_DOC_BYTES).toString('utf8'));
  } catch (e) {
    if (e instanceof GateError) throw e;
    fail(EXIT.USAGE, `--reference is not strict JSON: ${e.message}`);
  }
  const appId = lowerHex(ref?.app?.app_id, HEX40);
  const kp = typeof ref?.app?.key_provider_id === 'string' && /^[0-9a-f]+$/.test(ref.app.key_provider_id) ? ref.app.key_provider_id : '';
  const images = Array.isArray(ref?.images) ? ref.images.filter((im) => ['mrtd', 'rtmr0', 'rtmr1', 'rtmr2'].every((k) => lowerHex(im?.[k], HEX96))) : [];
  if (!appId || !kp || images.length === 0) fail(EXIT.USAGE, '--reference needs app.app_id, app.key_provider_id and images[] with mrtd, rtmr0-2');
  return { appId, keyProviderId: kp, images: images.map((im) => ({ mrtd: im.mrtd.toLowerCase(), rtmr0: im.rtmr0.toLowerCase(), rtmr1: im.rtmr1.toLowerCase(), rtmr2: im.rtmr2.toLowerCase() })) };
}

/** Pinned apps also pin app-id, the KMS key provider and the dstack image. */
function checkIdentity(ident, reference) {
  if (!reference) return;
  const ifail = (m) => fail(EXIT.IDENTITY, `${m}: pinned apps need an app update for this, a manifest bump does not help`);
  if (ident.appId !== reference.appId) ifail(`target app-id ${ident.appId || '(none)'} differs from the reference`);
  if (ident.keyProviderId !== reference.keyProviderId) ifail('target KMS key-provider id differs from the reference');
  const img = ident.image;
  if (!img || !reference.images.some((r) => r.mrtd === img.mrtd && r.rtmr0 === img.rtmr0 && r.rtmr1 === img.rtmr1 && r.rtmr2 === img.rtmr2)) {
    ifail('target dstack image (MRTD, RTMR0-2) is not in the reference');
  }
}

function checkInstance(instanceId, expect) {
  if (!expect) return;
  if (!instanceId) tfail('the target document carries no instance id, so it cannot be tied to the CVM that will serve');
  if (instanceId !== expect) tfail(`the target document is from instance ${instanceId}, not the expected ${expect}`);
}

function validatePhalaApiKey(raw) {
  if (typeof raw !== 'string') tfail('Phala Cloud API key must be a string');
  const key = raw.trim();
  if (!/^[\x21-\x7e]+$/.test(key)) {
    tfail('Phala Cloud API key is empty or contains invalid characters');
  }
  return key;
}

export function validateCvmId(raw) {
  if (typeof raw !== 'string' || (!CVM_UUID_RE.test(raw) && !CVM_PREFIX_RE.test(raw))) {
    fail(EXIT.USAGE, '--target-phala-cvm must be a Phala CVM UUID or cvm_<id> (not an app_ id)');
  }
  return CVM_UUID_RE.test(raw) ? raw.toLowerCase() : raw;
}

export function readPhalaApiKey() {
  const envKey = process.env.PHALA_CLOUD_API_KEY;
  if (envKey !== undefined && envKey !== '') {
    return validatePhalaApiKey(envKey);
  }
  const credPath = path.join(process.env.HOME || os.homedir(), '.phala-cloud', 'credentials.json');
  let rawBytes;
  try {
    rawBytes = readFileBounded('Phala Cloud credentials', credPath, MAX_CREDENTIALS_BYTES);
  } catch {
    tfail('Phala Cloud credentials could not be read (set PHALA_CLOUD_API_KEY or provide a regular non-symlink ~/.phala-cloud/credentials.json)');
  }
  let creds;
  try {
    creds = parseJsonStrict(rawBytes.toString('utf8'));
  } catch {
    tfail('Phala Cloud credentials file is not valid strict JSON');
  }
  if (!isObj(creds) || !isObj(creds.profiles)) {
    tfail('Phala Cloud credentials file is missing profiles');
  }
  const profileName = process.env.PHALA_CLOUD_PROFILE || creds.current_profile;
  if (typeof profileName !== 'string' || !profileName || !Object.hasOwn(creds.profiles, profileName)) {
    tfail('Phala Cloud credentials file has no matching active profile');
  }
  const profile = creds.profiles[profileName];
  if (!isObj(profile)) tfail('Phala Cloud credentials profile is malformed');
  const key = profile.apiKey || profile.api_key || profile.token;
  if (typeof key !== 'string' || !key) tfail('Phala Cloud credentials profile has no API key');
  return validatePhalaApiKey(key);
}

export function buildPhalaAttestationUrl(cvmId, testPhalaApiUrl = '') {
  const id = validateCvmId(cvmId);
  const baseRaw = testPhalaApiUrl || DEFAULT_PHALA_API_URL;
  const base = testPhalaApiUrl
    ? checkUrl('--test-phala-api-url', baseRaw)
    : checkUrl('Phala Cloud API URL', baseRaw, { hosts: PHALA_API_HOSTS });
  if (testPhalaApiUrl && (base.protocol !== 'http:' || !isLoopbackHost(base.hostname))) {
    fail(EXIT.USAGE, '--test-phala-api-url must be an http:// loopback URL');
  }
  if (/[?#]/.test(baseRaw) || base.search) fail(EXIT.USAGE, 'Phala Cloud API URL must not include a query string or fragment');
  const prefix = base.pathname.replace(/\/+$/, '');
  return new URL(`${base.origin}${prefix}/api/v1/cvms/${encodeURIComponent(id)}/attestation`);
}

function measureTcbInfo(doc, tcb, sourceLabel, { reference = null, expectInstanceId = '' } = {}, { requireTopLevelHashes = true } = {}) {
  if (!isObj(tcb) || typeof tcb.app_compose !== 'string') tfail(`${sourceLabel} tcb_info has no app_compose`);
  const out = measureAppCompose(Buffer.from(tcb.app_compose, 'utf8'), sourceLabel);
  for (const [label, v] of [['compose_hash', doc.compose_hash], ['tcb_info.compose_hash', tcb.compose_hash]]) {
    if (requireTopLevelHashes || v !== undefined) {
      if (lowerHex(v, HEX64) !== out.composeHash) tfail(`${sourceLabel} ${label} is missing or not sha256(app_compose)`);
    }
  }
  if (tcb.event_log === undefined) tfail(`${sourceLabel} tcb_info has no event_log`);
  const log = replayRtmr3(tcb.event_log);
  if (log.composeHash !== out.composeHash) tfail(`${sourceLabel} event_log compose-hash differs from sha256(app_compose)`);
  if (lowerHex(tcb.rtmr3, HEX96) !== log.rtmr3) tfail(`${sourceLabel} event_log RTMR3 replay does not match rtmr3`);
  const instanceId = log.instanceId || '';
  if (doc.instance_id !== undefined && lowerHex(doc.instance_id, /^[0-9a-f]+$/) !== instanceId) tfail(`${sourceLabel} instance_id differs from its event log`);
  checkInstance(instanceId, expectInstanceId);
  if (requireTopLevelHashes) {
    const appId = lowerHex(doc.app_id, HEX40) || '';
    if (log.appId && appId !== log.appId) tfail(`${sourceLabel} app_id differs from its event log`);
  } else if (doc.app_id !== undefined) {
    const docAppId = lowerHex(doc.app_id, HEX40);
    if (!docAppId || docAppId !== log.appId) tfail(`${sourceLabel} app_id differs from its event log`);
  }
  const image = ['mrtd', 'rtmr0', 'rtmr1', 'rtmr2'].every((k) => lowerHex(tcb[k], HEX96))
    ? { mrtd: tcb.mrtd.toLowerCase(), rtmr0: tcb.rtmr0.toLowerCase(), rtmr1: tcb.rtmr1.toLowerCase(), rtmr2: tcb.rtmr2.toLowerCase() } : null;
  // Identity comes from measured events only, never from the document's own fields.
  checkIdentity({ appId: log.appId, keyProviderId: log.keyProviderId, image }, reference);
  return { ...out, instanceId };
}

/**
 * Measures a target document (attestation bundle, Worker.Info, Phala Cloud CVM
 * attestation, or app_compose). With `reference`, checks app-id, key provider
 * and image; with `expectInstanceId`, requires the document to come from that
 * instance.
 */
export function measureTarget(bytes, { reference = null, expectInstanceId = '' } = {}) {
  if (bytes.length > MAX_ATTESTATION_BYTES) tfail('target document is too large');
  let doc;
  try {
    doc = parseJsonStrict(bytes.toString('utf8'));
  } catch (e) {
    tfail(`target document is not strict JSON: ${e.message}`);
  }
  if (!isObj(doc)) tfail('target document must be a JSON object');

  if ('quote' in doc && 'event_log' in doc) {
    if (doc.attested !== true) tfail('attestation bundle is not attested');
    const quote = typeof doc.quote === 'string' && /^[0-9a-fA-F]+$/.test(doc.quote) && doc.quote.length % 2 === 0 ? Buffer.from(doc.quote, 'hex') : null;
    if (!quote || quote.length < REPORT_DATA_OFFSET + 64) tfail('attestation bundle quote is malformed');
    const reportData = quote.subarray(REPORT_DATA_OFFSET, REPORT_DATA_OFFSET + 64);
    const rd = lowerHex(doc.report_data_hex, /^[0-9a-f]{128}$/);
    if (!rd || rd !== reportData.toString('hex')) tfail('attestation bundle report_data_hex differs from the quote');
    const confinement = reportData.subarray(32).toString('hex');
    if (confinement === ZERO64) tfail('attestation reports no confinement hash');
    if (typeof doc.confinement_hash === 'string' && doc.confinement_hash.trim() !== '' && doc.confinement_hash.trim().toLowerCase() !== confinement) {
      tfail('attestation bundle confinement_hash differs from the quote');
    }
    const log = replayRtmr3(doc.event_log);
    if (log.rtmr3 !== quote.subarray(RTMR3_OFFSET, RTMR3_OFFSET + MEASUREMENT_BYTES).toString('hex')) {
      tfail('event_log RTMR3 replay does not match the quote');
    }
    checkInstance(log.instanceId, expectInstanceId);
    const m = (off) => quote.subarray(off, off + MEASUREMENT_BYTES).toString('hex');
    checkIdentity({ appId: log.appId, keyProviderId: log.keyProviderId,
      image: { mrtd: m(MRTD_OFFSET), rtmr0: m(RTMR0_OFFSET), rtmr1: m(RTMR0_OFFSET + 48), rtmr2: m(RTMR0_OFFSET + 96) } }, reference);
    return { composeHash: log.composeHash, confinementHash: confinement, source: 'attestation bundle', instanceId: log.instanceId };
  }

  if (typeof doc.tcb_info === 'string') {
    if (doc.tcb_info === '') tfail('Worker.Info has an empty tcb_info (public_tcbinfo is off)');
    let tcb;
    try {
      tcb = parseJsonStrict(doc.tcb_info);
    } catch (e) {
      tfail(`Worker.Info tcb_info is not strict JSON: ${e.message}`);
    }
    return measureTcbInfo(doc, tcb, 'guest agent Worker.Info', { reference, expectInstanceId }, { requireTopLevelHashes: true });
  }

  if (isObj(doc.tcb_info)) {
    return measureTcbInfo(doc, doc.tcb_info, 'Phala Cloud CVM attestation', { reference, expectInstanceId }, { requireTopLevelHashes: false });
  }

  if (typeof doc.docker_compose_file === 'string') {
    checkInstance('', expectInstanceId);
    return { ...measureAppCompose(bytes, 'app_compose.json'), identityUnchecked: true };
  }
  tfail('target document is neither an attestation bundle, a guest agent Worker.Info, a Phala Cloud CVM attestation, nor an app_compose.json');
}

// --- check ----------------------------------------------------------------

export function findRelease(manifest, target) {
  const r = manifest.releases.find((x) => x.compose_hash === target.composeHash);
  if (!r) return { listed: false, reason: 'compose_hash is not listed' };
  if (!r.confinement_hashes.includes(target.confinementHash)) return { listed: false, reason: `compose_hash is listed (role ${r.role}) without this confinement hash` };
  return { listed: true, role: r.role };
}

async function measure(opts, timeoutMs) {
  const mopts = { reference: opts.reference, expectInstanceId: opts.expectInstanceId };
  if (opts.targetPhalaCvm) {
    const u = buildPhalaAttestationUrl(opts.targetPhalaCvm, opts.testPhalaApiUrl);
    if (!opts.testPhalaApiUrl && (u.protocol !== 'https:' || !PHALA_API_HOSTS.has(u.hostname.toLowerCase()))) {
      fail(EXIT.USAGE, 'refusing to send Phala Cloud API key to a non-Phala host');
    }
    if (opts.testPhalaApiUrl && (u.protocol !== 'http:' || !isLoopbackHost(u.hostname))) {
      fail(EXIT.USAGE, 'refusing to send Phala Cloud API key to a non-loopback test URL');
    }
    const apiKey = readPhalaApiKey();
    let bytes;
    try {
      bytes = await httpGet(u, {
        maxBytes: MAX_ATTESTATION_BYTES,
        timeoutMs,
        headers: {
          'X-API-Key': apiKey,
          'X-Phala-Version': PHALA_API_VERSION,
          'User-Agent': 'malibu-enclave-gate/1',
          Accept: 'application/json',
        },
      });
    } catch (e) {
      if (e instanceof GateError && e.code === EXIT.VERIFY) throw new GateError(EXIT.TARGET, `target: ${e.message}`);
      throw e;
    }
    const measured = measureTarget(bytes, mopts);
    if (measured.source !== 'Phala Cloud CVM attestation') tfail('Phala Cloud CVM attestation response has no measured tcb_info');
    return measured;
  }
  if (opts.targetUrl) {
    const u = checkUrl('--target-url', opts.targetUrl);
    let bytes;
    try {
      bytes = await httpGet(u, { maxBytes: MAX_ATTESTATION_BYTES, timeoutMs });
    } catch (e) {
      if (e instanceof GateError && e.code === EXIT.VERIFY) throw new GateError(EXIT.TARGET, `target: ${e.message}`);
      throw e;
    }
    return measureTarget(bytes, mopts);
  }
  if (opts.targetFile) {
    let bytes;
    try {
      bytes = readFileBounded('--target-file', opts.targetFile, MAX_ATTESTATION_BYTES);
    } catch (e) {
      if (e instanceof GateError) throw new GateError(EXIT.TARGET, e.message);
      throw e;
    }
    return measureTarget(bytes, mopts);
  }
  const composeHash = lowerHex(opts.composeHash, HEX64);
  if (!composeHash || composeHash === ZERO64) fail(EXIT.USAGE, '--target-compose-hash must be 64 hex');
  let confinementHash;
  if (opts.confinementHash) {
    confinementHash = lowerHex(opts.confinementHash, HEX64);
    if (!confinementHash || confinementHash === ZERO64) fail(EXIT.USAGE, '--target-confinement-hash must be 64 hex');
  } else {
    confinementHash = confinementFromComposeText(readFileBounded('--confinement-from-compose', opts.confinementFromCompose, 8 * MAX_DOC_BYTES).toString('utf8'));
  }
  return { composeHash, confinementHash, source: 'operator-supplied hash', identityUnchecked: true };
}

/**
 * Order: measure the target, then the deny list (a revoked target is reported
 * as such even when the manifest is unavailable), then the manifest.
 */
export async function runCheck(opts, log) {
  const timeoutMs = opts.timeout * 1000;
  const target = await measure(opts, timeoutMs);
  log(`target compose_hash=${target.composeHash} confinement_hash=${target.confinementHash} (from ${target.source}${target.instanceId ? `, instance ${target.instanceId}` : ''})`);
  if (target.identityUnchecked) log('note: app-id, KMS key provider and image not checked for this source');
  const manifestUrl = checkUrl('--manifest-url', opts.manifestUrl, { hosts: MANIFEST_HOSTS });
  const deny = await fetchDenyListDoc(manifestUrl, opts.denyKey, { timeoutMs });
  if (deny.revoked.has(target.composeHash)) {
    return { code: EXIT.REVOKED, target, revoked: deny.revoked, denyVersion: deny.version, message: 'target compose_hash is REVOKED in the signed deny list' };
  }
  log('deny list verified; target not revoked');
  const manifest = await fetchManifest(manifestUrl, opts.releaseKey, { timeoutMs });
  log(`live manifest verified: version ${manifest.version}, issued_at ${manifest.issued_at}, ${manifest.releases.length} releases`);
  const hit = findRelease(manifest, target);
  if (!hit.listed) return { code: EXIT.UNLISTED, target, manifest, revoked: deny.revoked, denyVersion: deny.version, message: `target ${hit.reason} in manifest v${manifest.version}` };
  return { code: EXIT.OK, target, manifest, revoked: deny.revoked, denyVersion: deny.version, message: `target is listed (role ${hit.role}) in manifest v${manifest.version}` };
}

// --- publish --------------------------------------------------------------

function run(bin, args, { cwd, env } = {}) {
  try {
    return execFileSync(bin, args, { cwd, env, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'], maxBuffer: 8 * MAX_DOC_BYTES });
  } catch (e) {
    const detail = e.stderr ? String(e.stderr).trim().split('\n').slice(-3).join(' | ') : `exit ${e.status}`;
    fail(EXIT.PUBLISH, `${path.basename(bin)} ${args[0]} failed: ${detail}`);
  }
}

function checkKeyFile(p) {
  let st;
  try {
    st = fs.lstatSync(p);
  } catch {
    fail(EXIT.USAGE, 'release signing key file could not be read');
  }
  if (!st.isFile()) fail(EXIT.USAGE, 'release signing key file must be a regular, non-symlink file');
  if ((st.mode & 0o077) !== 0) fail(EXIT.USAGE, 'release signing key file must not be readable by group or others (chmod 600)');
}

/** True when a git remote URL names github.com/<repo>. */
export function isGithubRemote(url, repo) {
  const r = repo.toLowerCase();
  const u = String(url).trim().toLowerCase().replace(/\.git$/, '').replace(/\/$/, '');
  return u === `https://github.com/${r}` || u === `git@github.com:${r}` || u === `ssh://git@github.com/${r}`;
}

function sha256File(p) {
  return crypto.createHash('sha256').update(readFileBounded(p, p, 8 * MAX_DOC_BYTES)).digest('hex');
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

/** Builtins that load or run other code; a pinned signer may not import them. */
const LOADER_BUILTINS = new Set(['node:vm', 'node:module', 'node:worker_threads', 'node:child_process', 'node:inspector', 'node:wasi']);
const DYNAMIC_LOAD_RE = /\bimport\s*\(|\brequire\s*\(|createRequire|\beval\s*\(|\bFunction\s*\(|process\.(?:binding|dlopen|_linkedBinding)|WebAssembly/;

/** Verifier and signer get no credentials: PATH, HOME and LANG only. */
function localEnv() {
  return { PATH: process.env.PATH, HOME: process.env.HOME || os.homedir(), LANG: 'C' };
}

/** git and gh: the credentials they need to fetch, push and open the PR. */
function childEnv() {
  const env = { PATH: process.env.PATH, HOME: process.env.HOME || os.homedir(), LANG: 'C', GIT_TERMINAL_PROMPT: '0' };
  for (const k of ['GH_TOKEN', 'GITHUB_TOKEN', 'GH_CONFIG_DIR', 'SSH_AUTH_SOCK', 'GIT_SSH_COMMAND', 'XDG_CONFIG_HOME']) {
    if (process.env[k]) env[k] = process.env[k];
  }
  return env;
}

export async function runPublish(opts, log) {
  if (opts.composeHash) fail(EXIT.USAGE, 'publish signs only a measured target: give --target-url, --target-phala-cvm or --target-file (a guest agent Worker.Info or Phala Cloud CVM attestation)');
  if (!opts.expectInstanceId) fail(EXIT.USAGE, 'publish needs --expect-instance-id (the CVM whose measurement is signed)');
  const commit = lowerHex(opts.commit, HEX40);
  if (!commit || commit === '0'.repeat(40)) fail(EXIT.USAGE, '--commit must be the 40-hex reviewed malibu-core commit deployed on the target');
  if (!opts.malibuRepo) fail(EXIT.USAGE, '--malibu-repo (a local MalibuAI/malibu checkout) is required');
  if (!opts.verifier) fail(EXIT.USAGE, '--app-compose-verifier (deploy/tee/verify_app_compose.py) is required');
  const keyFile = process.env.MALIBU_RELEASE_SIGNING_KEY_FILE || '';
  if (!keyFile) fail(EXIT.USAGE, 'MALIBU_RELEASE_SIGNING_KEY_FILE must name the release signing key file');
  checkKeyFile(keyFile);

  const first = await runCheck(opts, log);
  if (first.code === EXIT.OK) {
    log(`${first.message}; nothing to publish`);
    return EXIT.OK;
  }
  if (first.code === EXIT.REVOKED) fail(EXIT.REVOKED, first.message);
  log(first.message);
  const { target, manifest: live, revoked, denyVersion } = first;
  if (!target.appCompose) fail(EXIT.USAGE, 'publish needs the app_compose document: use --target-phala-cvm or the guest agent Worker.Info');

  const env = childEnv();
  // 1. The measured app_compose must be the reviewed deployment of --commit.
  const scratch = fs.mkdtempSync(path.join(os.tmpdir(), 'enclave-release-'));
  const keyAbs = path.resolve(keyFile);
  const repo = path.resolve(opts.malibuRepo);
  const branch = `enclave-release/${target.composeHash.slice(0, 12)}-${new Date().toISOString().replace(/[-:]/g, '').replace(/\..*$/, '')}`;
  const wt = path.join(scratch, 'wt');
  const git = (args, cwd = repo) => run(opts.gitBin, args, { cwd, env });
  let worktreeAdded = false;
  let pushed = false;
  let prUrl = '';
  let minDenyVersion = denyVersion;
  let version = 0;
  try {
    const appComposePath = path.join(scratch, 'app_compose.json');
    fs.writeFileSync(appComposePath, target.appCompose, { mode: 0o600, flag: 'wx' });
    const verifierRepo = path.resolve(path.dirname(opts.verifier), '..', '..');
    log(`verifying the measured app_compose against malibu-core ${commit} (${path.basename(opts.verifier)} --target prod)`);
    try {
      execFileSync(opts.pythonBin, ['-I', '-B', opts.verifier, appComposePath, '--target', 'prod', '--commit', commit],
        { cwd: verifierRepo, env: localEnv(), stdio: ['ignore', 'inherit', 'inherit'] });
    } catch (e) {
      fail(EXIT.PUBLISH, `the measured app_compose is not the reviewed deployment of ${commit} (verify_app_compose exit ${e.status}); nothing was signed`);
    }

    // 2. The signer comes from MalibuAI/malibu and is the pinned version.
    const origin = git(['config', '--get', 'remote.origin.url']).trim();
    if (!isGithubRemote(origin, opts.githubRepo)) fail(EXIT.PUBLISH, `--malibu-repo's origin is not github.com/${opts.githubRepo}`);
    git(['fetch', '--quiet', 'origin', 'main']);
    git(['worktree', 'add', '--quiet', '-b', branch, wt, 'origin/main']);
    worktreeAdded = true;
    const pins = opts.signerPins || SIGNER_SHA256;
    for (const [rel, want] of Object.entries(pins)) {
      if (sha256File(path.join(wt, rel)) !== want) {
        fail(EXIT.PUBLISH, `${rel} on origin/main is not the version pinned in enclave_release_gate.mjs; review it and bump SIGNER_SHA256`);
      }
      // The sha256 pins are the control: the signer sees the key path, so only reviewed bytes run.
      // As a backstop, a pinned script may load only node: builtins (no code loaders) and other
      // pinned scripts, through static imports; any dynamic loading refuses.
      const src = fs.readFileSync(path.join(wt, rel), 'utf8');
      if (DYNAMIC_LOAD_RE.test(src)) fail(EXIT.PUBLISH, `${rel} loads code dynamically; refusing to hand it the signing key`);
      for (const m of src.matchAll(/\bfrom\s*['"]([^'"]+)['"]|\bimport\s*['"]([^'"]+)['"]/g)) {
        const spec = m[1] || m[2];
        if (spec.startsWith('node:') && !LOADER_BUILTINS.has(spec)) continue;
        const dep = path.posix.normalize(path.posix.join(path.posix.dirname(rel), spec));
        if (!spec.startsWith('./') || !Object.hasOwn(pins, dep)) {
          fail(EXIT.PUBLISH, `${rel} loads ${spec}, which is not pinned; refusing to hand it the signing key`);
        }
      }
    }

    // 3. Monotonic against both the committed and the live manifest.
    const wellKnown = path.join(wt, 'public', '.well-known');
    const committed = verifyManifest(
      readFileBounded('committed manifest', path.join(wellKnown, MANIFEST_NAME), MAX_DOC_BYTES),
      readFileBounded('committed manifest signature', path.join(wellKnown, `${MANIFEST_NAME}.sig`), 64),
      opts.releaseKey,
    );
    if (committed.version < live.version) {
      fail(EXIT.PUBLISH, `origin/main holds manifest v${committed.version} but the site serves v${live.version}; apps would ignore a bump from it`);
    }
    const committedDenyPath = path.join(wellKnown, DENYLIST_NAME);
    const committedDenySigPath = path.join(wellKnown, `${DENYLIST_NAME}.sig`);
    const hasDeny = fs.existsSync(committedDenyPath);
    const hasDenySig = fs.existsSync(committedDenySigPath);
    if (hasDeny || hasDenySig) {
      if (!hasDeny || !hasDenySig) {
        fail(EXIT.DENYLIST, `origin/main is missing ${hasDeny ? `${DENYLIST_NAME}.sig` : DENYLIST_NAME}`);
      }
      const committedDeny = verifyDenyListDoc(
        readFileBounded('committed deny list', committedDenyPath, MAX_DOC_BYTES),
        readFileBounded('committed deny list signature', committedDenySigPath, 64),
        opts.denyKey,
      );
      if (committedDeny.revoked.has(target.composeHash)) {
        fail(EXIT.REVOKED, `target compose_hash is REVOKED in origin/main deny list v${committedDeny.version}`);
      }
      if (denyVersion < committedDeny.version) {
        fail(EXIT.DENYLIST, `deny list version regressed: origin/main holds v${committedDeny.version} but the site served v${denyVersion}`);
      }
      minDenyVersion = Math.max(minDenyVersion, committedDeny.version);
    }
    const signArgs = ['scripts/sign-enclave-releases.mjs', '--key', keyAbs, '--out', 'public/.well-known', '--add-release',
      '--compose-hash', target.composeHash, '--confinement-hash', target.confinementHash, '--commit', commit];
    try {
      execFileSync(opts.nodeBin, signArgs, { cwd: wt, env: localEnv(), stdio: ['ignore', 'inherit', 'inherit'] });
    } catch (e) {
      fail(EXIT.PUBLISH, `sign-enclave-releases.mjs --add-release failed (exit ${e.status}${e.status === 2 ? ': usage; is --add-release on origin/main?' : ''})`);
    }
    const signed = verifyManifest(
      readFileBounded('signed manifest', path.join(wellKnown, MANIFEST_NAME), MAX_DOC_BYTES),
      readFileBounded('signed manifest signature', path.join(wellKnown, `${MANIFEST_NAME}.sig`), 64),
      opts.releaseKey,
    );
    const hit = findRelease(signed, target);
    // The live current release still serves until the switch, unless revoked.
    const liveCurrent = live.releases.find((r) => r.role === 'current' && !revoked.has(r.compose_hash));
    if (!hit.listed || hit.role !== 'current' || signed.version <= Math.max(committed.version, live.version)
        || (liveCurrent && !liveCurrent.confinement_hashes.every((c) => findRelease(signed, { composeHash: liveCurrent.compose_hash, confinementHash: c }).listed))) {
      fail(EXIT.PUBLISH, 'the signed manifest must list the target as current, keep the live current release, and raise the version');
    }
    version = signed.version;
    log(`signed manifest v${version} lists the target as current`);
    const status = git(['status', '--porcelain'], wt).split('\n').filter(Boolean).map((l) => l.slice(3)).sort();
    const expected = [`public/.well-known/${MANIFEST_NAME}`, `public/.well-known/${MANIFEST_NAME}.sig`];
    if (JSON.stringify(status) !== JSON.stringify(expected)) fail(EXIT.PUBLISH, 'signing changed files other than the manifest and its signature');
    git(['add', '--', ...expected], wt);
    const title = `chore: publish signed enclave release manifest v${version}`;
    git(['commit', '--quiet', '-m', `${title}\n\nAdds compose_hash ${target.composeHash} (malibu-core ${commit}) as current.`], wt);
    git(['push', '--quiet', '-u', 'origin', branch], wt);
    pushed = true;
    const body = [
      `Signed enclave release manifest v${version}.`,
      '',
      `- current: compose_hash \`${target.composeHash}\``,
      `- confinement_hash \`${target.confinementHash}\``,
      `- malibu_core_commit \`${commit}\``,
      `- measured from: ${target.source}; app_compose checked with malibu-core \`deploy/tee/verify_app_compose.py --target prod --commit ${commit}\``,
      '',
      'Opened by malibu-core `scripts/ops/gateway-roll.sh --mode manifest-publish`. Merge once `test-and-build` is green; the gateway switch waits until the site serves this version.',
    ].join('\n');
    prUrl = run(opts.ghBin, ['pr', 'create', '-R', opts.githubRepo, '--base', 'main', '--head', branch, '--title', title, '--body', body], { cwd: wt, env }).trim().split('\n').pop();
    log(`opened ${prUrl}`);
  } finally {
    if (pushed && !prUrl) {
      try { run(opts.gitBin, ['push', '--quiet', 'origin', '--delete', branch], { cwd: repo, env }); } catch { log(`could not delete the pushed branch ${branch}; delete it by hand`); }
    }
    if (worktreeAdded) {
      try { run(opts.gitBin, ['worktree', 'remove', '--force', wt], { cwd: repo, env }); } catch {}
    }
    try { run(opts.gitBin, ['branch', '-D', branch], { cwd: repo, env }); } catch {}
    fs.rmSync(scratch, { recursive: true, force: true });
  }

  if (opts.noWait) {
    log('not waiting for the site (--no-wait); run --mode manifest-check before switching');
    return EXIT.UNLISTED;
  }
  const deadline = Date.now() + opts.liveTimeout * 1000;
  let lastPollErr = '';
  let lastPollCode = EXIT.PUBLISH;
  let attempt = 0;
  log(`waiting up to ${opts.liveTimeout}s for the site to serve manifest v${version} (merge ${prUrl})`);
  for (;;) {
    if (attempt > 0 && Date.now() >= deadline) {
      const suffix = lastPollErr ? ` (last error: ${lastPollErr})` : '';
      const what = lastPollCode === EXIT.DENYLIST ? 'a verified deny list' : 'the target';
      fail(lastPollCode, `the site does not serve manifest v${version} with ${what} after ${opts.liveTimeout}s${suffix}; PR: ${prUrl}`);
    }
    attempt++;
    try {
      const manifestUrl = checkUrl('--manifest-url', opts.manifestUrl, { hosts: MANIFEST_HOSTS });
      const pollTimeout = () => (opts.liveTimeout > 0 ? Math.min(opts.timeout * 1000, Math.max(1, deadline - Date.now())) : opts.timeout * 1000);
      const now = await fetchManifest(manifestUrl, opts.releaseKey, { timeoutMs: pollTimeout() });
      if (now.version >= version && findRelease(now, target).listed) {
        const nowDeny = await fetchDenyListDoc(manifestUrl, opts.denyKey, { timeoutMs: pollTimeout() });
        if (nowDeny.version < minDenyVersion) {
          throw new GateError(EXIT.DENYLIST, `deny list version regressed from v${minDenyVersion} to v${nowDeny.version}`, { fatal: true });
        }
        if (nowDeny.revoked.has(target.composeHash)) {
          throw new GateError(EXIT.REVOKED, 'target compose_hash was REVOKED in the signed deny list while waiting for the manifest', { fatal: true });
        }
        log(`live manifest v${now.version} lists the target`);
        return EXIT.OK;
      }
      lastPollCode = EXIT.PUBLISH;
      lastPollErr = '';
    } catch (e) {
      if (e instanceof GateError && (e.code === EXIT.REVOKED || e.fatal)) throw e;
      if (!(e instanceof GateError)) throw e;
      lastPollErr = e.message;
      lastPollCode = e.code === EXIT.DENYLIST ? EXIT.DENYLIST : EXIT.PUBLISH;
      log(`poll: ${e.message}`);
    }
    if (Date.now() >= deadline) {
      const suffix = lastPollErr ? ` (last error: ${lastPollErr})` : '';
      const what = lastPollCode === EXIT.DENYLIST ? 'a verified deny list' : 'the target';
      fail(lastPollCode, `the site does not serve manifest v${version} with ${what} after ${opts.liveTimeout}s${suffix}; PR: ${prUrl}`);
    }
    await sleep(Math.min(opts.pollInterval * 1000, Math.max(0, deadline - Date.now())));
  }
}

// --- CLI ------------------------------------------------------------------

const USAGE = `usage: enclave_release_gate.mjs check|publish [options]
  target (one): --target-url URL | --target-phala-cvm CVM_ID | --target-file PATH |
                --target-compose-hash HEX (--target-confinement-hash HEX | --confinement-from-compose PATH)  (check only)
  --expect-instance-id HEX  require the target document to come from this dstack instance
  --reference PATH          sdk/reference/malibu-tee-reference.json (app-id, KMS, image pins)
  --manifest-url URL        default ${DEFAULT_MANIFEST_URL}
  --timeout SECONDS         per request, 1..120 (default 20)
  publish: --commit SHA --malibu-repo PATH --app-compose-verifier PATH, key path in MALIBU_RELEASE_SIGNING_KEY_FILE
           [--github-repo OWNER/NAME] [--live-timeout SECONDS (default 1800)] [--poll-interval SECONDS (default 15)]
           [--no-wait] [--gh-bin PATH] [--git-bin PATH] [--node-bin PATH] [--python-bin PATH]
  tests only (loopback --manifest-url): --test-release-pubkey-hex HEX --test-denylist-pubkey-hex HEX
           --test-signer-pins PATH=SHA256[,PATH=SHA256] --test-app-compose-verifier PATH
           --test-phala-api-url URL`;

export function parseArgs(argv) {
  const [cmd, ...rest] = argv;
  if (cmd === '-h' || cmd === '--help') return { help: true };
  if (cmd !== 'check' && cmd !== 'publish') fail(EXIT.USAGE, 'first argument must be check or publish');
  const o = {
    cmd, manifestUrl: DEFAULT_MANIFEST_URL, timeout: 20, targetUrl: '', targetPhalaCvm: '', targetFile: '', composeHash: '', confinementHash: '',
    confinementFromCompose: '', expectInstanceId: '', referencePath: '', commit: '', malibuRepo: '', verifier: '',
    githubRepo: 'MalibuAI/malibu', liveTimeout: 1800, pollInterval: 15, noWait: false, ghBin: 'gh', gitBin: 'git',
    nodeBin: process.execPath, pythonBin: 'python3', testReleaseHex: '', testDenyHex: '', testSignerPins: '', testVerifier: '',
    testPhalaApiUrl: '',
  };
  const flags = {
    '--manifest-url': 'manifestUrl', '--target-url': 'targetUrl', '--target-phala-cvm': 'targetPhalaCvm', '--target-file': 'targetFile', '--target-compose-hash': 'composeHash',
    '--target-confinement-hash': 'confinementHash', '--confinement-from-compose': 'confinementFromCompose', '--commit': 'commit',
    '--expect-instance-id': 'expectInstanceId', '--reference': 'referencePath', '--app-compose-verifier': 'verifier',
    '--malibu-repo': 'malibuRepo', '--github-repo': 'githubRepo', '--gh-bin': 'ghBin', '--git-bin': 'gitBin',
    '--node-bin': 'nodeBin', '--python-bin': 'pythonBin', '--test-release-pubkey-hex': 'testReleaseHex',
    '--test-denylist-pubkey-hex': 'testDenyHex', '--test-signer-pins': 'testSignerPins', '--test-app-compose-verifier': 'testVerifier',
    '--test-phala-api-url': 'testPhalaApiUrl',
  };
  const ints = { '--timeout': ['timeout', 1, 120], '--live-timeout': ['liveTimeout', 0, 86400], '--poll-interval': ['pollInterval', 1, 600] };
  const seen = new Set();
  for (let i = 0; i < rest.length; i++) {
    const a = rest[i];
    if (a === '--no-wait') { o.noWait = true; continue; }
    if (!(a in flags) && !(a in ints)) fail(EXIT.USAGE, `unknown argument ${a.startsWith('--') ? a : ''}`.trim());
    if (seen.has(a)) fail(EXIT.USAGE, `duplicate argument ${a}`);
    seen.add(a);
    const v = rest[++i];
    if (v === undefined || v === '') fail(EXIT.USAGE, `${a} needs a value`);
    if (a in ints) {
      const [k, lo, hi] = ints[a];
      if (!/^[0-9]{1,6}$/.test(v) || Number(v) < lo || Number(v) > hi) fail(EXIT.USAGE, `${a} must be an integer in ${lo}..${hi}`);
      o[k] = Number(v);
    } else {
      o[flags[a]] = v;
    }
  }
  const sources = [o.targetUrl, o.targetPhalaCvm, o.targetFile, o.composeHash].filter(Boolean).length;
  if (sources !== 1) fail(EXIT.USAGE, 'give exactly one target: --target-url, --target-phala-cvm, --target-file or --target-compose-hash');
  if (o.targetPhalaCvm) o.targetPhalaCvm = validateCvmId(o.targetPhalaCvm);
  if (o.composeHash && Boolean(o.confinementHash) === Boolean(o.confinementFromCompose)) {
    fail(EXIT.USAGE, '--target-compose-hash needs exactly one of --target-confinement-hash or --confinement-from-compose');
  }
  if (!o.composeHash && (o.confinementHash || o.confinementFromCompose)) fail(EXIT.USAGE, '--target-confinement-hash / --confinement-from-compose go with --target-compose-hash');
  if (o.expectInstanceId) {
    const id = lowerHex(o.expectInstanceId, /^[0-9a-f]{16,128}$/);
    if (!id) fail(EXIT.USAGE, '--expect-instance-id must be hex');
    o.expectInstanceId = id;
  }
  if (!/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(o.githubRepo)) fail(EXIT.USAGE, '--github-repo must be OWNER/NAME');
  const mu = checkUrl('--manifest-url', o.manifestUrl, { hosts: MANIFEST_HOSTS });
  if (!mu.pathname.endsWith(`/${MANIFEST_NAME}`) || mu.search) fail(EXIT.USAGE, `--manifest-url must end in /${MANIFEST_NAME} without a query`);
  const loopback = mu.protocol === 'http:';
  if (!loopback && (mu.port || mu.pathname !== `/.well-known/${MANIFEST_NAME}`)) {
    fail(EXIT.USAGE, `--manifest-url must be https://malibu.tech/.well-known/${MANIFEST_NAME}`);
  }
  if (o.testReleaseHex || o.testDenyHex || o.testSignerPins || o.testVerifier || o.testPhalaApiUrl) {
    if (!loopback) fail(EXIT.USAGE, 'test options are accepted only with a loopback --manifest-url');
    if (o.targetUrl && checkUrl('--target-url', o.targetUrl).protocol !== 'http:') fail(EXIT.USAGE, 'test options are accepted only with a loopback target');
    if (o.testPhalaApiUrl) {
      const tu = checkUrl('--test-phala-api-url', o.testPhalaApiUrl);
      if (tu.protocol !== 'http:' || !isLoopbackHost(tu.hostname) || tu.search) {
        fail(EXIT.USAGE, '--test-phala-api-url must be an http:// loopback URL without a query');
      }
    }
  }
  if (o.targetUrl && checkUrl('--target-url', o.targetUrl).protocol === 'http:' && !loopback) {
    fail(EXIT.USAGE, 'an http:// --target-url is for tests only (with a loopback --manifest-url and throwaway keys)');
  }
  // A loopback manifest is for tests only: it must come with throwaway keys, never the pinned ones,
  // so a replayed (older) signed manifest or deny list can never stand in for the live one.
  if (loopback) {
    const rel = (o.testReleaseHex || '').toLowerCase();
    const den = (o.testDenyHex || '').toLowerCase();
    if (!rel || !den || rel === RELEASE_PUBLIC_KEY_HEX || den === DENYLIST_PUBLIC_KEY_HEX
        || rel === DENYLIST_PUBLIC_KEY_HEX || den === RELEASE_PUBLIC_KEY_HEX) {
      fail(EXIT.USAGE, 'a loopback --manifest-url needs --test-release-pubkey-hex and --test-denylist-pubkey-hex (throwaway keys, not the pinned ones)');
    }
  }
  o.releaseKey = publicKeyFromHex(o.testReleaseHex || RELEASE_PUBLIC_KEY_HEX);
  o.denyKey = publicKeyFromHex(o.testDenyHex || DENYLIST_PUBLIC_KEY_HEX);
  if (o.testSignerPins) {
    o.signerPins = {};
    for (const pair of o.testSignerPins.split(',')) {
      const [rel, sha] = pair.split('=');
      if (!rel || !HEX64.test(sha || '')) fail(EXIT.USAGE, '--test-signer-pins must be PATH=SHA256[,...]');
      o.signerPins[rel] = sha;
    }
  }
  if (o.testVerifier) o.verifier = o.testVerifier;
  o.reference = o.referencePath ? readReference(o.referencePath) : null;
  return o;
}

export async function main(argv, { log = (m) => console.log(`[enclave-gate] ${m}`), error = (m) => console.error(`[enclave-gate] ${m}`) } = {}) {
  try {
    const o = parseArgs(argv);
    if (o.help) {
      log(USAGE);
      return EXIT.OK;
    }
    if (o.cmd === 'publish') return await runPublish(o, log);
    const res = await runCheck(o, log);
    (res.code === EXIT.OK ? log : error)(res.message);
    return res.code;
  } catch (e) {
    if (e instanceof GateError) {
      error(`ERROR: ${e.message}`);
      if (e.code === EXIT.USAGE) error(USAGE);
      return e.code;
    }
    error(`ERROR: unexpected failure (${e && e.name ? e.name : 'error'})`);
    return EXIT.INTERNAL;
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href) {
  main(process.argv.slice(2)).then((code) => { process.exitCode = code; });
}
