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
 *   --target-phala-cvm-id UUID
 *                        GET https://cloud-api.phala.com/api/v1/cvms/<uuid>/attestation
 *                        (X-API-Key from PHALA_CLOUD_API_KEY or
 *                        ~/.phala-cloud/credentials.json, mode 0600; override path
 *                        with --phala-credentials-file). Requires a present,
 *                        self-consistent TDX quote in app_certificates.
 *   --target-file PATH   the same documents, saved byte for byte.
 *   --target-compose-hash HEX (check only) with --target-confinement-hash HEX or
 *                        --confinement-from-compose PATH.
 * --expect-instance-id HEX binds the document to one CVM (its dstack instance id).
 *
 * A deploy-safety check on the operator's own instance, not a trust decision:
 * the TDX quote signature and certificate chain are not verified here (the
 * apps verify the quote signature via DCAP). For --target-phala-cvm-id, trust
 * rests on TLS + X-API-Key to https://cloud-api.phala.com (analogous to TLS
 * to the guest agent for --target-url); quote/RTMR3/MRTD checks here are
 * self-consistency checks against the fetched document. The Phala app-cert
 * quote's report_data is KMS/cert metadata (not the gateway confinement hash).
 * Publish relies on verify_app_compose.py to tie the measurement to reviewed
 * code, and requires a present, self-consistent quote on the leaf certificate.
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
export const MANIFEST_NAME = 'malibu-enclave-releases.json';
export const DENYLIST_NAME = 'malibu-enclave-denylist.json';
export const SCHEMA_VERSION = 1;
export const EXIT = Object.freeze({ OK: 0, INTERNAL: 1, USAGE: 2, VERIFY: 3, UNLISTED: 10, REVOKED: 11, PUBLISH: 12, DENYLIST: 13, TARGET: 14, IDENTITY: 15 });
/** Accepted manifest hosts; http:// to loopback is accepted for tests only. */
const MANIFEST_HOSTS = new Set(['malibu.tech']);
const PHALA_CLOUD_API_ORIGIN = 'https://cloud-api.phala.com';
const PHALA_API_VERSION = '2026-06-23';
const PHALA_USER_AGENT = 'phala-cli/1.3.1';
const PHALA_CVM_UUID_RE = /^(?:[0-9a-fA-F]{32}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$/;
function isInvalidPhalaToken(token) {
  for (let i = 0; i < token.length; i++) {
    const c = token.charCodeAt(i);
    if (c < 0x21 || c > 0x7e) return true;
  }
  return false;
}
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
  constructor(code, message) {
    super(message);
    this.code = code;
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

/** GET with a size cap and timeout; no redirects; 200 only. */
export function httpGet(url, { maxBytes = MAX_DOC_BYTES, timeoutMs = 20000, headers = {} } = {}) {
  const u = url instanceof URL ? url : new URL(url);
  const mod = u.protocol === 'https:' ? https : http;
  const reqHeaders = { 'Cache-Control': 'no-cache', Pragma: 'no-cache', Accept: '*/*', 'User-Agent': 'malibu-enclave-release-gate', ...headers };
  return new Promise((resolve, reject) => {
    const req = mod.get(u, { headers: reqHeaders, timeout: timeoutMs }, (res) => {
      if (res.statusCode !== 200) {
        res.resume();
        reject(new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} returned HTTP ${res.statusCode}`));
        return;
      }
      const chunks = [];
      let total = 0;
      res.on('data', (c) => {
        total += c.length;
        if (total > maxBytes) {
          req.destroy();
          reject(new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} exceeds ${maxBytes} bytes`));
          return;
        }
        chunks.push(c);
      });
      res.on('end', () => resolve(Buffer.concat(chunks)));
      res.on('error', () => reject(new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} failed while reading`)));
    });
    req.on('timeout', () => req.destroy(new Error('timeout')));
    req.on('error', (e) => reject(new GateError(EXIT.VERIFY, `GET ${u.origin}${u.pathname} failed: ${e.message === 'timeout' ? 'timed out' : (e.code || 'network error')}`)));
  });
}

function readFileBounded(label, p, maxBytes, { requirePrivateMode = false, sizeErrorCode = EXIT.VERIFY } = {}) {
  let fd;
  try {
    fd = fs.openSync(p, fs.constants.O_RDONLY | (fs.constants.O_NOFOLLOW ?? 0) | (fs.constants.O_NONBLOCK ?? 0));
    const st = fs.fstatSync(fd);
    if (!st.isFile()) fail(EXIT.USAGE, `${label} must be a regular, non-symlink file`);
    if (requirePrivateMode && (st.mode & 0o077) !== 0) {
      fail(EXIT.USAGE, `${label} must not be readable by group or others (chmod 600)`);
    }
    if (st.size > maxBytes) fail(sizeErrorCode, `${label} exceeds ${maxBytes} bytes`);
    const chunks = [];
    const buf = Buffer.allocUnsafe(Math.min(65536, maxBytes + 1));
    let total = 0;
    for (;;) {
      const n = fs.readSync(fd, buf, 0, Math.min(buf.length, maxBytes + 1 - total), null);
      if (n === 0) break;
      total += n;
      if (total > maxBytes) fail(sizeErrorCode, `${label} exceeds ${maxBytes} bytes`);
      chunks.push(Buffer.from(buf.subarray(0, n)));
    }
    return Buffer.concat(chunks, total);
  } catch (e) {
    if (e instanceof GateError) throw e;
    fail(EXIT.USAGE, `${label} could not be read (regular, non-symlink${requirePrivateMode ? ', mode 0600' : ''} file required)`);
  } finally {
    if (fd !== undefined) fs.closeSync(fd);
  }
}

function normalizePhalaCvmId(raw) {
  if (typeof raw !== 'string' || !PHALA_CVM_UUID_RE.test(raw)) {
    fail(EXIT.USAGE, '--target-phala-cvm-id must be a UUID (32 hex digits, with or without hyphens)');
  }
  return raw.replace(/-/g, '').toLowerCase();
}

function loadPhalaApiToken(credentialsFile) {
  const envRaw = process.env.PHALA_CLOUD_API_KEY;
  if (typeof envRaw === 'string' && envRaw.length > 0) {
    const token = envRaw.trim();
    if (!token) fail(EXIT.USAGE, 'PHALA_CLOUD_API_KEY must not be empty or whitespace');
    if (isInvalidPhalaToken(token)) fail(EXIT.USAGE, 'PHALA_CLOUD_API_KEY must contain only printable ASCII characters without whitespace');
    return token;
  }
  const p = credentialsFile || path.join(os.homedir(), '.phala-cloud', 'credentials.json');
  const bytes = readFileBounded('Phala credentials file', p, MAX_DOC_BYTES, { requirePrivateMode: true, sizeErrorCode: EXIT.USAGE });
  let doc;
  try {
    doc = parseJsonStrict(bytes.toString('utf8'));
  } catch {
    fail(EXIT.USAGE, 'Phala credentials file is not valid strict JSON');
  }
  if (!isObj(doc) || typeof doc.current_profile !== 'string' || doc.current_profile === '' || !isObj(doc.profiles)
      || !Object.hasOwn(doc.profiles, doc.current_profile) || !isObj(doc.profiles[doc.current_profile])) {
    fail(EXIT.USAGE, 'Phala credentials file is missing profiles[current_profile]');
  }
  const profile = doc.profiles[doc.current_profile];
  if (!Object.hasOwn(profile, 'token') || typeof profile.token !== 'string') {
    fail(EXIT.USAGE, 'Phala credentials file profile is missing token');
  }
  const token = profile.token.trim();
  if (!token || isInvalidPhalaToken(token)) fail(EXIT.USAGE, 'Phala credentials file token is empty or contains invalid characters');
  return token;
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

export function verifyDenyList(bytes, sig, publicKey) {
  if (!Buffer.isBuffer(sig) || sig.length !== 64) fail(EXIT.DENYLIST, 'deny list signature must be exactly 64 bytes');
  if (!crypto.verify(null, bytes, publicKey, sig)) fail(EXIT.DENYLIST, 'deny list signature does not verify under the pinned deny-list key');
  let d;
  try {
    d = parseJsonStrict(bytes.toString('utf8'));
  } catch (e) {
    fail(EXIT.DENYLIST, `deny list is not strict JSON: ${e.message}`);
  }
  if (!isObj(d) || !Array.isArray(d.revoked)) fail(EXIT.DENYLIST, 'deny list must have a revoked array');
  return new Set(d.revoked.map((h) => {
    const v = lowerHex(h, HEX64);
    if (!v) fail(EXIT.DENYLIST, 'deny list revoked entries must be 64 hex');
    return v;
  }));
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

export async function fetchDenyList(manifestUrl, publicKey, opts) {
  try {
    const url = siblingUrl(manifestUrl, DENYLIST_NAME, true);
    const bytes = await httpGet(url, opts);
    const sig = await httpGet(siblingUrl(url, '.sig'), { ...opts, maxBytes: 64 });
    return verifyDenyList(bytes, sig, publicKey);
  } catch (e) {
    if (e instanceof GateError && e.code === EXIT.VERIFY) throw new GateError(EXIT.DENYLIST, `deny list: ${e.message}`);
    throw e;
  }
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
    if (name in found) found[name].push(payload);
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

function checkPhalaQuote(rawQuote, tcb, replayedRtmr3) {
  const quote = typeof rawQuote === 'string' && /^[0-9a-fA-F]+$/.test(rawQuote) && rawQuote.length % 2 === 0
    ? Buffer.from(rawQuote, 'hex') : null;
  if (!quote || quote.length < REPORT_DATA_OFFSET + 64) tfail('Phala Cloud CVM attestation quote is malformed');
  const qm = (off) => quote.subarray(off, off + MEASUREMENT_BYTES).toString('hex');
  const checks = [
    ['mrtd', MRTD_OFFSET],
    ['rtmr0', RTMR0_OFFSET],
    ['rtmr1', RTMR0_OFFSET + 48],
    ['rtmr2', RTMR0_OFFSET + 96],
    ['rtmr3', RTMR3_OFFSET],
  ];
  for (const [k, off] of checks) {
    if (lowerHex(tcb[k], HEX96) !== qm(off)) tfail(`Phala Cloud CVM attestation quote ${k.toUpperCase()} differs from tcb_info.${k}`);
  }
  if (replayedRtmr3 !== qm(RTMR3_OFFSET)) tfail('Phala Cloud CVM attestation event_log RTMR3 replay does not match the quote');
}

/**
 * Measures a target document (attestation bundle, Worker.Info, Phala Cloud CVM
 * attestation, or app_compose). With `reference`, checks app-id, key provider
 * and image; with `expectInstanceId`, requires the document to come from that
 * instance; with `expectKind === 'phala'`, requires the Phala Cloud attestation
 * envelope; with `requireQuote`, requires a valid self-consistent TDX quote.
 */
export function measureTarget(bytes, { reference = null, expectInstanceId = '', expectKind = null, requireQuote = false } = {}) {
  if (bytes.length > MAX_ATTESTATION_BYTES) tfail('target document is too large');
  let doc;
  try {
    doc = parseJsonStrict(bytes.toString('utf8'));
  } catch (e) {
    tfail(`target document is not strict JSON: ${e.message}`);
  }
  if (!isObj(doc)) tfail('target document must be a JSON object');

  if (expectKind === 'phala' && !isObj(doc.tcb_info)) {
    tfail('Phala Cloud CVM attestation response is missing tcb_info object');
  }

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
    if (!isObj(tcb) || typeof tcb.app_compose !== 'string') tfail('Worker.Info tcb_info has no app_compose');
    const out = measureAppCompose(Buffer.from(tcb.app_compose, 'utf8'), 'guest agent Worker.Info');
    for (const [label, v] of [['compose_hash', doc.compose_hash], ['tcb_info.compose_hash', tcb.compose_hash]]) {
      if (lowerHex(v, HEX64) !== out.composeHash) tfail(`Worker.Info ${label} is missing or not sha256(app_compose)`);
    }
    if (tcb.event_log === undefined) tfail('Worker.Info tcb_info has no event_log');
    const log = replayRtmr3(tcb.event_log);
    if (log.composeHash !== out.composeHash) tfail('Worker.Info event_log compose-hash differs from sha256(app_compose)');
    if (lowerHex(tcb.rtmr3, HEX96) !== log.rtmr3) tfail('Worker.Info event_log RTMR3 replay does not match rtmr3');
    const instanceId = log.instanceId || '';
    if (doc.instance_id !== undefined && lowerHex(doc.instance_id, /^[0-9a-f]+$/) !== instanceId) tfail('Worker.Info instance_id differs from its event log');
    checkInstance(instanceId, expectInstanceId);
    const appId = lowerHex(doc.app_id, HEX40) || '';
    if (log.appId && appId !== log.appId) tfail('Worker.Info app_id differs from its event log');
    const image = ['mrtd', 'rtmr0', 'rtmr1', 'rtmr2'].every((k) => lowerHex(tcb[k], HEX96))
      ? { mrtd: tcb.mrtd.toLowerCase(), rtmr0: tcb.rtmr0.toLowerCase(), rtmr1: tcb.rtmr1.toLowerCase(), rtmr2: tcb.rtmr2.toLowerCase() } : null;
    // Identity comes from measured events only, never from the document's own fields.
    checkIdentity({ appId: log.appId, keyProviderId: log.keyProviderId, image }, reference);
    return { ...out, instanceId };
  }

  if (isObj(doc.tcb_info)) {
    if (doc.is_online !== true) tfail('Phala Cloud CVM attestation must report is_online: true');
    if (doc.error !== undefined && doc.error !== null && doc.error !== '') tfail('Phala Cloud CVM attestation reported an error');
    const tcb = doc.tcb_info;
    if (typeof tcb.app_compose !== 'string') tfail('Phala Cloud CVM attestation tcb_info has no app_compose');
    const out = measureAppCompose(Buffer.from(tcb.app_compose, 'utf8'), 'Phala Cloud CVM attestation');
    if (doc.compose_hash !== undefined && doc.compose_hash !== null && lowerHex(doc.compose_hash, HEX64) !== out.composeHash) {
      tfail('Phala Cloud CVM attestation compose_hash is not sha256(app_compose)');
    }
    if (tcb.compose_hash !== undefined && tcb.compose_hash !== null && lowerHex(tcb.compose_hash, HEX64) !== out.composeHash) {
      tfail('Phala Cloud CVM attestation tcb_info.compose_hash is not sha256(app_compose)');
    }
    if (tcb.event_log === undefined) tfail('Phala Cloud CVM attestation tcb_info has no event_log');
    const log = replayRtmr3(tcb.event_log);
    if (log.composeHash !== out.composeHash) tfail('Phala Cloud CVM attestation event_log compose-hash differs from sha256(app_compose)');
    if (lowerHex(tcb.rtmr3, HEX96) !== log.rtmr3) tfail('Phala Cloud CVM attestation event_log RTMR3 replay does not match rtmr3');
    const instanceId = log.instanceId || '';
    if (doc.instance_id !== undefined && doc.instance_id !== null && lowerHex(doc.instance_id, /^[0-9a-f]+$/) !== instanceId) {
      tfail('Phala Cloud CVM attestation instance_id differs from its event log');
    }
    checkInstance(instanceId, expectInstanceId);
    if (doc.app_id !== undefined && doc.app_id !== null && (!log.appId || lowerHex(doc.app_id, HEX40) !== log.appId)) {
      tfail('Phala Cloud CVM attestation app_id differs from its event log');
    }
    let hasQuote = false;
    if (doc.app_certificates !== undefined && doc.app_certificates !== null) {
      if (!Array.isArray(doc.app_certificates)) tfail('Phala Cloud CVM attestation app_certificates must be an array');
      if (doc.app_certificates.length > 0) {
        const positionedCount = doc.app_certificates.filter((c) => isObj(c) && c.position_in_chain !== undefined && c.position_in_chain !== null).length;
        for (let i = 0; i < doc.app_certificates.length; i++) {
          const cert = doc.app_certificates[i];
          if (!isObj(cert)) tfail(`Phala Cloud CVM attestation app_certificates[${i}] must be an object`);
          if (cert.app_id !== undefined && cert.app_id !== null && (!log.appId || lowerHex(cert.app_id, HEX40) !== log.appId)) {
            tfail(`Phala Cloud CVM attestation app_certificates[${i}].app_id differs from its event log`);
          }
          if (positionedCount > 0 && !Number.isInteger(cert.position_in_chain)) {
            tfail(`Phala Cloud CVM attestation app_certificates[${i}].position_in_chain must be an integer`);
          }
        }
        let leaf;
        if (positionedCount > 0) {
          const leaves = doc.app_certificates.filter((c) => c.position_in_chain === 0);
          if (leaves.length !== 1) tfail('Phala Cloud CVM attestation app_certificates must contain exactly one entry with position_in_chain 0');
          leaf = leaves[0];
        } else {
          leaf = doc.app_certificates[0];
        }
        for (const cert of doc.app_certificates) {
          if (cert.quote !== undefined && cert.quote !== null) {
            checkPhalaQuote(cert.quote, tcb, log.rtmr3);
            if (cert === leaf) hasQuote = true;
          }
        }
        if (requireQuote && !hasQuote) {
          tfail('Phala Cloud CVM attestation leaf certificate is missing a TDX quote');
        }
      }
    }
    if (requireQuote && !hasQuote) tfail('Phala Cloud CVM attestation is missing a TDX quote in app_certificates');
    const image = ['mrtd', 'rtmr0', 'rtmr1', 'rtmr2'].every((k) => lowerHex(tcb[k], HEX96))
      ? { mrtd: tcb.mrtd.toLowerCase(), rtmr0: tcb.rtmr0.toLowerCase(), rtmr1: tcb.rtmr1.toLowerCase(), rtmr2: tcb.rtmr2.toLowerCase() } : null;
    // Identity comes from measured events only, never from the document's own fields.
    checkIdentity({ appId: log.appId, keyProviderId: log.keyProviderId, image }, reference);
    return { ...out, instanceId, hasQuote };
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
  if (opts.targetPhalaCvmId) {
    const baseUrl = opts.testPhalaApiBaseUrl ? checkUrl('--test-phala-api-base-url', opts.testPhalaApiBaseUrl) : new URL(PHALA_CLOUD_API_ORIGIN);
    const isProdOrigin = !opts.testPhalaApiBaseUrl && baseUrl.origin === PHALA_CLOUD_API_ORIGIN;
    const isLoopbackTest = Boolean(opts.testPhalaApiBaseUrl) && opts.manifestLoopback && baseUrl.protocol === 'http:' && isLoopbackHost(baseUrl.hostname);
    if (!isProdOrigin && !isLoopbackTest) fail(EXIT.USAGE, 'refusing to send Phala Cloud API key to an unexpected origin');
    const u = new URL(`/api/v1/cvms/${opts.targetPhalaCvmId}/attestation`, baseUrl.origin);
    if (u.origin !== baseUrl.origin) fail(EXIT.USAGE, 'resolved Phala Cloud API URL origin mismatch');
    const token = loadPhalaApiToken(opts.phalaCredentialsFile);
    let bytes;
    try {
      bytes = await httpGet(u, {
        maxBytes: MAX_ATTESTATION_BYTES,
        timeoutMs,
        headers: {
          'X-API-Key': token,
          'X-Phala-Version': PHALA_API_VERSION,
          'User-Agent': PHALA_USER_AGENT,
          Accept: 'application/json',
          'Cache-Control': 'no-cache',
          Pragma: 'no-cache',
        },
      });
    } catch (e) {
      if (e instanceof GateError && e.code === EXIT.VERIFY) throw new GateError(EXIT.TARGET, `target: ${e.message}`);
      throw e;
    }
    return measureTarget(bytes, { ...mopts, expectKind: 'phala', requireQuote: true });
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
  const revoked = await fetchDenyList(manifestUrl, opts.denyKey, { timeoutMs });
  if (revoked.has(target.composeHash)) {
    return { code: EXIT.REVOKED, target, revoked, message: 'target compose_hash is REVOKED in the signed deny list' };
  }
  log('deny list verified; target not revoked');
  const manifest = await fetchManifest(manifestUrl, opts.releaseKey, { timeoutMs });
  log(`live manifest verified: version ${manifest.version}, issued_at ${manifest.issued_at}, ${manifest.releases.length} releases`);
  const hit = findRelease(manifest, target);
  if (!hit.listed) return { code: EXIT.UNLISTED, target, manifest, revoked, message: `target ${hit.reason} in manifest v${manifest.version}` };
  return { code: EXIT.OK, target, manifest, message: `target is listed (role ${hit.role}) in manifest v${manifest.version}` };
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
  if (opts.composeHash) fail(EXIT.USAGE, 'publish signs only a measured target: give --target-url, --target-phala-cvm-id or --target-file (a guest agent Worker.Info or Phala Cloud CVM attestation)');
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
  const { target, manifest: live, revoked } = first;
  if (!target.appCompose) fail(EXIT.USAGE, 'publish needs the app_compose document: use the guest agent Worker.Info or Phala Cloud CVM attestation');
  if (target.source === 'Phala Cloud CVM attestation' && !target.hasQuote) {
    fail(EXIT.TARGET, 'publish requires a present, self-consistent TDX quote in Phala Cloud CVM attestation');
  }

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
  log(`waiting up to ${opts.liveTimeout}s for the site to serve manifest v${version} (merge ${prUrl})`);
  for (;;) {
    try {
      const now = await fetchManifest(checkUrl('--manifest-url', opts.manifestUrl, { hosts: MANIFEST_HOSTS }), opts.releaseKey, { timeoutMs: opts.timeout * 1000 });
      if (now.version >= version && findRelease(now, target).listed) {
        log(`live manifest v${now.version} lists the target`);
        return EXIT.OK;
      }
    } catch (e) {
      if (!(e instanceof GateError)) throw e;
      log(`poll: ${e.message}`);
    }
    if (Date.now() >= deadline) fail(EXIT.PUBLISH, `the site does not serve manifest v${version} with the target after ${opts.liveTimeout}s; PR: ${prUrl}`);
    await sleep(Math.min(opts.pollInterval * 1000, Math.max(0, deadline - Date.now())));
  }
}

// --- CLI ------------------------------------------------------------------

const USAGE = `usage: enclave_release_gate.mjs check|publish [options]
  target (one): --target-url URL | --target-phala-cvm-id UUID | --target-file PATH |
                --target-compose-hash HEX (--target-confinement-hash HEX | --confinement-from-compose PATH)  (check only)
  --phala-credentials-file PATH
                            with --target-phala-cvm-id (default ~/.phala-cloud/credentials.json, mode 0600)
  --expect-instance-id HEX  require the target document to come from this dstack instance
  --reference PATH          sdk/reference/malibu-tee-reference.json (app-id, KMS, image pins)
  --manifest-url URL        default ${DEFAULT_MANIFEST_URL}
  --timeout SECONDS         per request, 1..120 (default 20)
  publish: --commit SHA --malibu-repo PATH --app-compose-verifier PATH, key path in MALIBU_RELEASE_SIGNING_KEY_FILE
           [--github-repo OWNER/NAME] [--live-timeout SECONDS (default 1800)] [--poll-interval SECONDS (default 15)]
           [--no-wait] [--gh-bin PATH] [--git-bin PATH] [--node-bin PATH] [--python-bin PATH]
  tests only (loopback --manifest-url): --test-release-pubkey-hex HEX --test-denylist-pubkey-hex HEX
           --test-signer-pins PATH=SHA256[,PATH=SHA256] --test-app-compose-verifier PATH
           --test-phala-api-base-url URL`;

export function parseArgs(argv) {
  const [cmd, ...rest] = argv;
  if (cmd === '-h' || cmd === '--help') return { help: true };
  if (cmd !== 'check' && cmd !== 'publish') fail(EXIT.USAGE, 'first argument must be check or publish');
  const o = {
    cmd, manifestUrl: DEFAULT_MANIFEST_URL, timeout: 20, targetUrl: '', targetPhalaCvmId: '', phalaCredentialsFile: '',
    targetFile: '', composeHash: '', confinementHash: '', confinementFromCompose: '', expectInstanceId: '',
    referencePath: '', commit: '', malibuRepo: '', verifier: '', githubRepo: 'MalibuAI/malibu', liveTimeout: 1800,
    pollInterval: 15, noWait: false, ghBin: 'gh', gitBin: 'git', nodeBin: process.execPath, pythonBin: 'python3',
    testReleaseHex: '', testDenyHex: '', testSignerPins: '', testVerifier: '', testPhalaApiBaseUrl: '',
  };
  const flags = {
    '--manifest-url': 'manifestUrl', '--target-url': 'targetUrl', '--target-phala-cvm-id': 'targetPhalaCvmId',
    '--phala-credentials-file': 'phalaCredentialsFile', '--target-file': 'targetFile', '--target-compose-hash': 'composeHash',
    '--target-confinement-hash': 'confinementHash', '--confinement-from-compose': 'confinementFromCompose', '--commit': 'commit',
    '--expect-instance-id': 'expectInstanceId', '--reference': 'referencePath', '--app-compose-verifier': 'verifier',
    '--malibu-repo': 'malibuRepo', '--github-repo': 'githubRepo', '--gh-bin': 'ghBin', '--git-bin': 'gitBin',
    '--node-bin': 'nodeBin', '--python-bin': 'pythonBin', '--test-release-pubkey-hex': 'testReleaseHex',
    '--test-denylist-pubkey-hex': 'testDenyHex', '--test-signer-pins': 'testSignerPins', '--test-app-compose-verifier': 'testVerifier',
    '--test-phala-api-base-url': 'testPhalaApiBaseUrl',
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
  const sources = [o.targetUrl, o.targetPhalaCvmId, o.targetFile, o.composeHash].filter(Boolean).length;
  if (sources !== 1) fail(EXIT.USAGE, 'give exactly one target: --target-url, --target-phala-cvm-id, --target-file or --target-compose-hash');
  if (o.targetPhalaCvmId) o.targetPhalaCvmId = normalizePhalaCvmId(o.targetPhalaCvmId);
  if (o.phalaCredentialsFile && !o.targetPhalaCvmId) fail(EXIT.USAGE, '--phala-credentials-file goes with --target-phala-cvm-id');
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
  o.manifestLoopback = loopback;
  if (!loopback && (mu.port || mu.pathname !== `/.well-known/${MANIFEST_NAME}`)) {
    fail(EXIT.USAGE, `--manifest-url must be https://malibu.tech/.well-known/${MANIFEST_NAME}`);
  }
  if (o.testReleaseHex || o.testDenyHex || o.testSignerPins || o.testVerifier || o.testPhalaApiBaseUrl) {
    if (!loopback) fail(EXIT.USAGE, 'test options are accepted only with a loopback --manifest-url');
    if (o.targetUrl && checkUrl('--target-url', o.targetUrl).protocol !== 'http:') fail(EXIT.USAGE, 'test options are accepted only with a loopback target');
  }
  if (o.testPhalaApiBaseUrl) {
    const pb = checkUrl('--test-phala-api-base-url', o.testPhalaApiBaseUrl);
    if (pb.protocol !== 'http:' || !isLoopbackHost(pb.hostname) || pb.search || (pb.pathname && pb.pathname !== '/')) {
      fail(EXIT.USAGE, '--test-phala-api-base-url must be a loopback http:// origin without path, query, fragment or userinfo');
    }
    o.testPhalaApiBaseUrl = pb.origin;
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
