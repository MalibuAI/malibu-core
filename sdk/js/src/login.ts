import { spawn } from "node:child_process";
import { randomBytes } from "node:crypto";
import {
  chmodSync,
  existsSync,
  lstatSync,
  mkdirSync,
  readFileSync,
  readlinkSync,
  realpathSync,
  renameSync,
  rmSync,
  statSync,
  writeFileSync,
} from "node:fs";
import { homedir } from "node:os";
import { dirname, join, resolve } from "node:path";

import { DEFAULT_MALIBU_ORIGIN } from "./key-manager.js";

/** client_name sent to POST /v1/auth/device/start; the key is listed under it in Console. */
export const LOGIN_CLIENT_NAME = "malibu-cli";
export const CONSOLE_KEYS_URL = "https://malibu.tech/console/keys";
/** Per-request timeout for the device-flow calls, so a stalled request cannot hang login. */
const DEVICE_REQUEST_TIMEOUT_MS = 20_000;

export interface LoginIO {
  readonly stdout: (text: string) => void;
  readonly stderr: (text: string) => void;
  readonly env?: Record<string, string | undefined>;
  readonly fetch?: typeof globalThis.fetch;
  /** Waits between polls (default: setTimeout). */
  readonly sleep?: (ms: number) => Promise<void>;
  /** Current time in ms (default: Date.now). */
  readonly now?: () => number;
  /** Opens a URL in the browser; returns false when it could not (default: open / xdg-open / start). */
  readonly openUrl?: (url: string) => boolean;
  /** Reads all of stdin (default: process.stdin). */
  readonly readStdin?: () => Promise<string>;
}

export const LOGIN_USAGE = `Usage:
  malibu login [options]
  malibu logout

Signs in through your browser (OAuth device flow, RFC 8628): prints a link and
a short code, opens the link, and waits for you to approve it in the Malibu
Console. The API key Malibu issues is saved to $XDG_CONFIG_HOME/malibu/api_key
(default ~/.config/malibu/api_key) with mode 0600. It is never printed. The
key is listed as "${LOGIN_CLIENT_NAME}" at ${CONSOLE_KEYS_URL}, where you can
revoke it.

Options:
  --key-stdin         Read an existing key (mp_...) from stdin instead of the browser
  --no-browser        Print the link only (also the default over SSH)
  --force             Replace a key that is already saved
  --url <origin>      Malibu gateway (default: MALIBU_BASE_URL or ${DEFAULT_MALIBU_ORIGIN});
                      https, or http on localhost, 127.0.0.1 or [::1]
  -h, --help          Show this help

Headless: with MALIBU_API_KEY set, "malibu login" saves that key without a
browser. "malibu logout" deletes the saved key file; revoke the key itself in
the Console.
`;

/** The Malibu config directory: $XDG_CONFIG_HOME/malibu, default ~/.config/malibu. */
export function malibuConfigDir(env: Record<string, string | undefined> = process.env): string {
  const base =
    env.XDG_CONFIG_HOME && env.XDG_CONFIG_HOME !== ""
      ? env.XDG_CONFIG_HOME
      : join(env.HOME && env.HOME !== "" ? env.HOME : homedir(), ".config");
  return join(base, "malibu");
}

/** Path read by `malibu proxy` (readMalibuApiKeyFile) and written by `malibu login`. */
export function malibuApiKeyPath(env: Record<string, string | undefined> = process.env): string {
  return join(malibuConfigDir(env), "api_key");
}

/** Creates `dir` (and parents) and sets it to 0700. */
export function ensurePrivateDir(dir: string): void {
  mkdirSync(dir, { recursive: true, mode: 0o700 });
  if (process.platform !== "win32") chmodSync(dir, 0o700);
}

/**
 * Writes `data` to `path` atomically (temp file + rename) with `mode`. A
 * symlinked `path` (for example a dotfile-managed settings file) is written
 * through to its target, so the link survives.
 */
export function writeFileAtomic(path: string, data: string | Uint8Array, mode: number): void {
  let target = path;
  try {
    if (lstatSync(path).isSymbolicLink()) {
      // Follow the link even when its target does not exist yet (dangling).
      target = existsSync(path) ? realpathSync(path) : resolve(dirname(path), readlinkSync(path));
      mkdirSync(dirname(target), { recursive: true });
    }
  } catch {
    target = path; // does not exist yet
  }
  const tmp = `${target}.malibu-tmp-${process.pid}-${randomBytes(6).toString("hex")}`;
  writeFileSync(tmp, data, { mode, flag: "wx" });
  if (process.platform !== "win32") chmodSync(tmp, mode);
  try {
    renameSync(tmp, target);
  } catch (err) {
    rmSync(tmp, { force: true });
    throw err;
  }
}

/** Saves the API key with mode 0600 in a 0700 directory. */
export function saveMalibuApiKey(key: string, env: Record<string, string | undefined> = process.env): string {
  const path = malibuApiKeyPath(env);
  ensurePrivateDir(dirname(path));
  writeFileAtomic(path, `${key}\n`, 0o600);
  return path;
}

const KEY_SHAPE = /^[A-Za-z0-9_\-.]{8,512}$/;

export function validApiKeyShape(key: string): boolean {
  return KEY_SHAPE.test(key);
}

/** Normalizes a gateway origin: https (or loopback http), no path, no trailing /v1. */
export function normalizeOrigin(raw: string): string {
  let u: URL;
  try {
    u = new URL(raw.trim());
  } catch {
    throw new Error(`invalid gateway URL: ${raw}`);
  }
  const loopback = u.hostname === "127.0.0.1" || u.hostname === "localhost" || u.hostname === "[::1]";
  if (u.protocol !== "https:" && !(u.protocol === "http:" && loopback)) {
    throw new Error("the gateway URL must use https (http is allowed only for loopback)");
  }
  if (u.username || u.password || u.search || u.hash) {
    throw new Error("the gateway URL must not carry credentials, a query or a fragment");
  }
  const path = u.pathname.replace(/\/+$/, "").replace(/\/v1$/, "");
  if (path !== "") throw new Error("the gateway URL must be an origin such as https://api.malibu.tech");
  return u.origin;
}

export function resolveOrigin(flag: string | undefined, env: Record<string, string | undefined>): string {
  const envBase = env.MALIBU_BASE_URL && env.MALIBU_BASE_URL.trim() !== "" ? env.MALIBU_BASE_URL.trim() : undefined;
  return normalizeOrigin(flag ?? envBase ?? DEFAULT_MALIBU_ORIGIN);
}

function defaultOpenUrl(url: string): boolean {
  let parsed: URL;
  try {
    parsed = new URL(url);
  } catch {
    return false;
  }
  // Only open plain https links; the link is printed either way.
  if (parsed.protocol !== "https:" || /["\s^&|<>]/.test(url)) return false;
  const cmd =
    process.platform === "darwin"
      ? { file: "open", args: [url] }
      : process.platform === "win32"
        ? { file: "rundll32", args: ["url.dll,FileProtocolHandler", url] }
        : { file: "xdg-open", args: [url] };
  try {
    const child = spawn(cmd.file, cmd.args, { stdio: "ignore", detached: true });
    child.on("error", () => undefined);
    child.unref();
    return true;
  } catch {
    return false;
  }
}

async function defaultReadStdin(): Promise<string> {
  const chunks: Buffer[] = [];
  for await (const chunk of process.stdin) chunks.push(Buffer.from(chunk as Uint8Array));
  return Buffer.concat(chunks).toString("utf8");
}

interface DeviceStart {
  device_code: string;
  user_code: string;
  verification_uri: string;
  verification_uri_complete?: string;
  expires_in: number;
  interval?: number;
}

async function postJSON(
  fetchFn: typeof globalThis.fetch,
  url: string,
  body: unknown,
): Promise<{ status: number; json: Record<string, unknown> }> {
  const res = await fetchFn(url, {
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify(body),
    signal: AbortSignal.timeout(DEVICE_REQUEST_TIMEOUT_MS),
    // Never follow a redirect: the device code and the key stay on this host.
    redirect: "error",
  });
  let json: Record<string, unknown> = {};
  try {
    const parsed: unknown = await res.json();
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) json = parsed as Record<string, unknown>;
  } catch {
    json = {};
  }
  return { status: res.status, json };
}

function errorText(json: Record<string, unknown>): string {
  const err = json.error;
  if (err && typeof err === "object") {
    const e = err as Record<string, unknown>;
    const code = typeof e.code === "string" ? e.code : "";
    const msg = typeof e.message === "string" ? e.message : "";
    return [code, msg].filter(Boolean).join(": ");
  }
  return typeof err === "string" ? err : "";
}

export interface DeviceLoginOptions {
  readonly origin: string;
  readonly clientName?: string;
  readonly noBrowser: boolean;
}

/**
 * Runs the RFC 8628 device flow against /v1/auth/device/start and /poll and
 * returns the issued API key. Never prints the key.
 */
export async function deviceLogin(opts: DeviceLoginOptions, io: LoginIO): Promise<string> {
  const fetchFn = io.fetch ?? globalThis.fetch;
  const sleep = io.sleep ?? ((ms: number) => new Promise<void>((r) => setTimeout(r, ms)));
  const now = io.now ?? Date.now;
  const start = await postJSON(fetchFn, `${opts.origin}/v1/auth/device/start`, {
    client_name: opts.clientName ?? LOGIN_CLIENT_NAME,
  });
  if (start.status === 404) {
    throw new Error("browser sign-in is not available on this gateway; create a key in the Console and run: malibu login --key-stdin");
  }
  if (start.status !== 200) {
    const detail = errorText(start.json);
    throw new Error(`could not start sign-in (HTTP ${start.status}${detail ? `, ${detail}` : ""})`);
  }
  const s = start.json as unknown as DeviceStart;
  if (typeof s.device_code !== "string" || typeof s.user_code !== "string" || typeof s.verification_uri !== "string") {
    throw new Error("unexpected sign-in response from the gateway");
  }
  const link = typeof s.verification_uri_complete === "string" ? s.verification_uri_complete : s.verification_uri;
  io.stdout(`Open this link and approve the sign-in:\n\n  ${link}\n\nCheck that the page shows this code: ${s.user_code}\n\n`);
  const env = io.env ?? {};
  const remote = Boolean(env.SSH_CONNECTION || env.SSH_TTY);
  if (!opts.noBrowser && !remote) {
    const opened = (io.openUrl ?? defaultOpenUrl)(link);
    if (opened) io.stdout("Opened your browser. ");
  }
  io.stdout("Waiting for approval (Ctrl+C to cancel)...\n");

  // Clamp server-supplied timing so a bad reply cannot stall the loop.
  const clampInterval = (v: number) => Math.min(60, Math.max(1, v));
  let interval = clampInterval(Number.isFinite(s.interval) && s.interval ? s.interval : 5);
  const expiresIn = Number.isFinite(s.expires_in) && s.expires_in > 0 ? Math.min(s.expires_in, 1800) : 600;
  const deadline = now() + expiresIn * 1000;
  while (now() < deadline) {
    await sleep(interval * 1000);
    let poll: { status: number; json: Record<string, unknown> };
    try {
      poll = await postJSON(fetchFn, `${opts.origin}/v1/auth/device/poll`, { device_code: s.device_code });
    } catch {
      continue; // transient network error: keep polling until the code expires
    }
    if (poll.status === 200) {
      const key = typeof poll.json.api_key === "string" ? poll.json.api_key : poll.json.access_token;
      if (typeof key !== "string" || !validApiKeyShape(key)) {
        throw new Error(`the gateway approved the sign-in but returned no usable key; revoke any unused "${LOGIN_CLIENT_NAME}" key at ${CONSOLE_KEYS_URL} and run malibu login again`);
      }
      return key;
    }
    // RFC 8628 errors are a flat string ({"error":"authorization_pending"});
    // accept the gateway's nested {"error":{"code":...}} shape too.
    const err = poll.json.error;
    const code =
      typeof err === "string"
        ? err
        : err && typeof err === "object" && typeof (err as Record<string, unknown>).code === "string"
          ? ((err as Record<string, unknown>).code as string)
          : "";
    if (typeof poll.json.interval === "number" && poll.json.interval > 0) interval = clampInterval(poll.json.interval);
    switch (code) {
      case "authorization_pending":
        break;
      case "slow_down":
        interval = clampInterval(interval + 5);
        break;
      case "access_denied":
        throw new Error("the sign-in was denied");
      case "expired_token":
        throw new Error("the code expired; run malibu login again");
      case "invalid_grant":
        throw new Error("the sign-in is no longer valid; run malibu login again");
      default:
        if (poll.status >= 500 || poll.status === 429) break;
        throw new Error(`sign-in failed (HTTP ${poll.status}${code ? `, ${code}` : ""})`);
    }
  }
  throw new Error("the code expired before it was approved; run malibu login again");
}

interface ParsedLoginArgs {
  help: boolean;
  keyStdin: boolean;
  noBrowser: boolean;
  force: boolean;
  url?: string;
}

function parseLoginArgs(args: readonly string[]): ParsedLoginArgs {
  const out: ParsedLoginArgs = { help: false, keyStdin: false, noBrowser: false, force: false };
  for (let i = 0; i < args.length; i++) {
    const a = args[i]!;
    switch (a) {
      case "-h":
      case "--help":
        out.help = true;
        break;
      case "--key-stdin":
        out.keyStdin = true;
        break;
      case "--no-browser":
        out.noBrowser = true;
        break;
      case "--force":
        out.force = true;
        break;
      case "--url":
      case "--base-url": {
        const v = args[i + 1];
        if (v === undefined || v.startsWith("-")) throw new Error(`missing value for ${a}`);
        out.url = v;
        i++;
        break;
      }
      default:
        throw new Error(`unknown option: ${a}`);
    }
  }
  return out;
}

export async function runMalibuLoginCli(args: readonly string[], io: LoginIO): Promise<number> {
  let parsed: ParsedLoginArgs;
  try {
    parsed = parseLoginArgs(args);
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n\n${LOGIN_USAGE}`);
    return 2;
  }
  if (parsed.help) {
    io.stdout(LOGIN_USAGE);
    return 0;
  }
  const env = io.env ?? {};
  const path = malibuApiKeyPath(env);
  const saved = isRegularFile(path) ? (readFileSafe(path) ?? "").trim() : undefined;
  if (saved !== undefined && validApiKeyShape(saved) && !parsed.force) {
    io.stdout(`Already signed in: a key is saved in ${path}.\nRun "malibu login --force" to replace it, or "malibu logout" first.\n`);
    return 0;
  }

  let key: string;
  try {
    if (parsed.keyStdin) {
      key = (await (io.readStdin ?? defaultReadStdin)()).trim();
      if (!validApiKeyShape(key)) throw new Error("stdin did not contain an API key");
    } else if (env.MALIBU_API_KEY && env.MALIBU_API_KEY.trim() !== "") {
      key = env.MALIBU_API_KEY.trim();
      if (!validApiKeyShape(key)) throw new Error("MALIBU_API_KEY does not look like an API key");
      io.stdout("Using the key in MALIBU_API_KEY.\n");
    } else {
      const origin = resolveOrigin(parsed.url, env);
      key = await deviceLogin({ origin, noBrowser: parsed.noBrowser }, io);
    }
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n`);
    return 1;
  }

  try {
    saveMalibuApiKey(key, env);
  } catch (err) {
    io.stderr(`Error: could not save the key to ${path}: ${err instanceof Error ? err.message : String(err)}\n`);
    return 1;
  }
  io.stdout(
    `Signed in. Key saved to ${path} (mode 0600).\nNext: malibu connect <claude-code|codex|cursor|opencode|hermes>\nRevoke it any time at ${CONSOLE_KEYS_URL}\n`,
  );
  return 0;
}

function isRegularFile(path: string): boolean {
  try {
    return statSync(path).isFile();
  } catch {
    return false;
  }
}

function readFileSafe(path: string): string | undefined {
  try {
    return readFileSync(path, "utf8");
  } catch {
    return undefined;
  }
}

export async function runMalibuLogoutCli(
  args: readonly string[],
  io: LoginIO & { readonly connected?: readonly string[]; readonly backupDir?: string; readonly keptCopies?: readonly string[] },
): Promise<number> {
  if (args.includes("-h") || args.includes("--help")) {
    io.stdout(LOGIN_USAGE);
    return 0;
  }
  if (args.length > 0) {
    io.stderr(`Error: unknown option: ${args[0]}\n\n${LOGIN_USAGE}`);
    return 2;
  }
  const env = io.env ?? {};
  const path = malibuApiKeyPath(env);
  const existed = isRegularFile(path);
  if (!existed) {
    io.stdout(`No key saved in ${path}.\n`);
    return 0;
  }
  rmSync(path, { force: true });
  const connected = io.connected ?? [];
  io.stdout(
    `Deleted ${path}. The key itself still works until you revoke it at ${CONSOLE_KEYS_URL}\n` +
      (connected.length > 0
        ? `Still connected: ${connected.join(", ")}. They keep their settings and stop working once the key is revoked or the file is gone (opencode and codex read it). Undo with: malibu disconnect <harness>\n` +
          "claude-code and hermes configs hold a copy of the key until you disconnect them.\n"
        : "") +
      (io.backupDir && existsSync(io.backupDir)
        ? `Backups in ${io.backupDir} may also hold the key; disconnect removes them.\n`
        : "") +
      ((io.keptCopies ?? []).length > 0
        ? `These copies kept by disconnect may hold the key; delete them if you no longer need them:\n${(io.keptCopies ?? []).map((p) => `  ${p}`).join("\n")}\n`
        : ""),
  );
  return 0;
}
