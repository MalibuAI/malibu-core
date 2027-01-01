import { createHash } from "node:crypto";
import { chmodSync, existsSync, lstatSync, mkdirSync, readdirSync, readFileSync, realpathSync, rmSync, statSync } from "node:fs";
import { homedir } from "node:os";
import { basename, dirname, join } from "node:path";

import {
  DEFAULT_HYBRID_MALIBU_MODEL,
  DEFAULT_HYBRID_PROXY_PORT,
  DEFAULT_OPENAI_BASELINE_MODEL,
  HYBRID_POLICIES,
  hybridConfigPath,
  type HybridPolicy,
  readHybridConfig,
} from "./hybrid-router.js";
import { DEFAULT_MALIBU_ORIGIN } from "./key-manager.js";
import {
  CONSOLE_KEYS_URL,
  ensurePrivateDir,
  malibuApiKeyPath,
  malibuConfigDir,
  resolveOrigin,
  validApiKeyShape,
  writeFileAtomic,
} from "./login.js";
import { DEFAULT_PROXY_PORT } from "./proxy.js";

export const HARNESSES = ["claude-code", "codex", "cursor", "opencode", "hermes"] as const;
export type Harness = (typeof HARNESSES)[number];

/** Layer 2 auto-routing preset; the gateway picks a concrete model per request. */
export const DEFAULT_MODEL = "auto";
/** Used with --tee when no --model is given (catalog/models/deepseek/deepseek-v4.1-flash-1214-uncensored-tee.toml, trust_tier "tee"). */
export const DEFAULT_TEE_MODEL = "deepseek-v4.1-flash-1214-uncensored-tee";
export const PROXY_ORIGIN = `http://127.0.0.1:${DEFAULT_PROXY_PORT}`;
export const HYBRID_PROXY_ORIGIN = `http://127.0.0.1:${DEFAULT_HYBRID_PROXY_PORT}`;
/** Claude Code needs some auth token; with --tee the local proxy replaces it with the saved key. */
export const TEE_PLACEHOLDER_TOKEN = "malibu-local-proxy";
/** Placeholder token for claude-code --hybrid; the local hybrid proxy injects real credentials. */
export const HYBRID_PLACEHOLDER_TOKEN = "malibu-hybrid-local-proxy";
export { hybridConfigPath };

const MODEL_ID = /^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$/;
const BLOCK_START = "# >>> malibu connect";
const BLOCK_END = "# <<< malibu connect";

/** Claude Code model slots set by --model (same list as `malibu proxy --help`). */
export const CLAUDE_CODE_MODEL_SLOTS = [
  "ANTHROPIC_MODEL",
  "ANTHROPIC_DEFAULT_OPUS_MODEL",
  "ANTHROPIC_DEFAULT_SONNET_MODEL",
  "ANTHROPIC_DEFAULT_HAIKU_MODEL",
  "ANTHROPIC_SMALL_FAST_MODEL",
  "CLAUDE_CODE_SUBAGENT_MODEL",
] as const;
/** Removed from Claude Code's env block so no other credential or backend is used alongside Malibu. */
const CLAUDE_CODE_CONFLICTING_ENV = [
  "ANTHROPIC_API_KEY",
  "CLAUDE_CODE_USE_BEDROCK",
  "CLAUDE_CODE_USE_VERTEX",
  "CLAUDE_CODE_USE_FOUNDRY",
] as const;

export interface ConnectIO {
  readonly stdout: (text: string) => void;
  readonly stderr: (text: string) => void;
  readonly env?: Record<string, string | undefined>;
  /** Current time in ms, used for backup names (default: Date.now). */
  readonly now?: () => number;
}

export const CONNECT_USAGE = `Usage:
  malibu connect <harness> [--model auto|<id>] [--tee] [--hybrid [--hybrid-policy <balanced|conservative|aggressive>]] [--dry-run] [--url <origin>]
  malibu disconnect <harness>

Harnesses: ${HARNESSES.join(", ")}

Points a coding harness at Malibu with the key saved by "malibu login". Every
file is backed up first (under ~/.config/malibu/connect/), edits keep your
other settings, and running connect again is safe. "malibu disconnect"
restores each file byte for byte, or deletes it if connect created it.

Options:
  --model <id>   Model to use (default: ${DEFAULT_MODEL}, Malibu's auto-router). For
                 claude-code, leaving it out keeps Claude Code's own model slots.
  --tee          Route through the local EHBP proxy (${PROXY_ORIGIN}) for
                 -tee models (default model: ${DEFAULT_TEE_MODEL}).
                 Run "malibu proxy" and keep it running.
  --hybrid       Route through the local hybrid BYOK + Malibu proxy
                 (${HYBRID_PROXY_ORIGIN}) for claude-code or codex.
                 Run "malibu proxy --hybrid" and keep it running.
  --hybrid-policy <balanced|conservative|aggressive>
                 Policy written to ~/.config/malibu/hybrid.json (default: balanced).
  --dry-run      Show what would change without writing anything
  --url <origin> Malibu gateway (default: MALIBU_BASE_URL or ${DEFAULT_MALIBU_ORIGIN});
                 https, or http on localhost, 127.0.0.1 or [::1]
  -h, --help     Show this help

What each harness gets:
  claude-code  env block in ~/.claude/settings.json ($CLAUDE_CONFIG_DIR):
               ANTHROPIC_BASE_URL, ANTHROPIC_AUTH_TOKEN, and with --model or
               --tee the model slots (${CLAUDE_CODE_MODEL_SLOTS.join(", ")})
  codex        model_provider "malibu" in ~/.codex/config.toml ($CODEX_HOME),
               Responses API, key from MALIBU_API_KEY. --tee is not supported.
  opencode     provider "malibu" in ~/.config/opencode/opencode.json
  hermes       MALIBU_API_KEY / MALIBU_BASE_URL in ~/.hermes/.env and
               model.provider: malibu in ~/.hermes/config.yaml ($HERMES_HOME);
               needs the hermes-malibu plugin
  cursor       prints the settings to enter in Cursor (its settings are not
               in an editable file); --tee is not supported
`;

interface ParsedConnectArgs {
  help: boolean;
  harness?: Harness;
  model?: string;
  tee: boolean;
  hybrid: boolean;
  hybridPolicy?: HybridPolicy;
  dryRun: boolean;
  url?: string;
}

function parseConnectArgs(args: readonly string[], allowOptions: boolean): ParsedConnectArgs {
  const out: ParsedConnectArgs = { help: false, tee: false, hybrid: false, dryRun: false };
  const positional: string[] = [];
  for (let i = 0; i < args.length; i++) {
    const a = args[i]!;
    const value = (): string => {
      const v = args[i + 1];
      if (v === undefined || v.startsWith("-")) throw new Error(`missing value for ${a}`);
      i++;
      return v;
    };
    if (a === "-h" || a === "--help") out.help = true;
    else if (allowOptions && a === "--model") out.model = value();
    else if (allowOptions && a === "--tee") out.tee = true;
    else if (allowOptions && a === "--hybrid") out.hybrid = true;
    else if (allowOptions && a === "--hybrid-policy") {
      const p = value().toLowerCase();
      if (!(HYBRID_POLICIES as readonly string[]).includes(p)) {
        throw new Error(`--hybrid-policy must be one of ${HYBRID_POLICIES.join(", ")}`);
      }
      out.hybridPolicy = p as HybridPolicy;
    } else if (allowOptions && a === "--dry-run") out.dryRun = true;
    else if (allowOptions && (a === "--url" || a === "--base-url")) out.url = value();
    else if (a.startsWith("-")) throw new Error(`unknown option: ${a}`);
    else positional.push(a);
  }
  if (out.help) return out;
  if (positional.length !== 1) throw new Error("name exactly one harness");
  const h = positional[0]!.toLowerCase();
  const alias: Record<string, Harness> = { claude: "claude-code", claudecode: "claude-code", "codex-cli": "codex" };
  const harness = (HARNESSES as readonly string[]).includes(h) ? (h as Harness) : alias[h];
  if (!harness) throw new Error(`unknown harness: ${positional[0]} (choose one of ${HARNESSES.join(", ")})`);
  out.harness = harness;
  if (out.model !== undefined && !MODEL_ID.test(out.model)) {
    throw new Error("--model may contain only letters, digits and . _ : / - (up to 128 characters)");
  }
  return out;
}

/** POSIX single-quotes a path for a copy-paste shell command when it needs it. */
function shellQuote(path: string): string {
  return /^[A-Za-z0-9_./~+-]+$/.test(path) ? path : `'${path.replace(/'/g, `'\\''`)}'`;
}

function homeOf(env: Record<string, string | undefined>): string {
  return env.HOME && env.HOME !== "" ? env.HOME : homedir();
}

function sha256(text: string): string {
  return createHash("sha256").update(text, "utf8").digest("hex");
}

function readText(path: string): string | undefined {
  try {
    if (!statSync(path).isFile()) return undefined;
    return readFileSync(path, "utf8");
  } catch {
    return undefined;
  }
}

/** Harness config paths, honouring each tool's own config-dir variable. */
export function harnessPaths(env: Record<string, string | undefined>): {
  claudeSettings: string;
  codexConfig: string;
  opencodeConfig: string;
  opencodeJsonc: string;
  hermesEnv: string;
  hermesConfig: string;
  hermesPluginDir: string;
} {
  const home = homeOf(env);
  const nonEmpty = (v: string | undefined) => (v && v !== "" ? v : undefined);
  const claudeDir = nonEmpty(env.CLAUDE_CONFIG_DIR) ?? join(home, ".claude");
  const codexDir = nonEmpty(env.CODEX_HOME) ?? join(home, ".codex");
  const xdg = nonEmpty(env.XDG_CONFIG_HOME) ?? join(home, ".config");
  const hermesDir = nonEmpty(env.HERMES_HOME) ?? join(home, ".hermes");
  return {
    claudeSettings: join(claudeDir, "settings.json"),
    codexConfig: join(codexDir, "config.toml"),
    opencodeConfig: join(xdg, "opencode", "opencode.json"),
    opencodeJsonc: join(xdg, "opencode", "opencode.jsonc"),
    hermesEnv: join(hermesDir, ".env"),
    hermesConfig: join(hermesDir, "config.yaml"),
    hermesPluginDir: join(hermesDir, "plugins", "malibu"),
  };
}

// ---------------------------------------------------------------------------
// State and backups

interface StateFile {
  path: string;
  existed: boolean;
  backup?: string;
  mode?: number;
  writtenSha256: string;
}

interface ConnectState {
  version: 1;
  harness: Harness;
  connectedAt: string;
  model?: string;
  tee: boolean;
  files: StateFile[];
}

/** The config files each harness may touch. */
function harnessFiles(env: Record<string, string | undefined>, harness: Harness): string[] {
  const p = harnessPaths(env);
  switch (harness) {
    case "claude-code":
      return [p.claudeSettings];
    case "codex":
      return [p.codexConfig];
    case "opencode":
      return [p.opencodeConfig];
    case "hermes":
      return [p.hermesEnv, p.hermesConfig];
    default:
      return [];
  }
}

function connectDir(env: Record<string, string | undefined>): string {
  return join(malibuConfigDir(env), "connect");
}

function statePath(env: Record<string, string | undefined>, harness: Harness): string {
  return join(connectDir(env), `${harness}.json`);
}

function loadState(env: Record<string, string | undefined>, harness: Harness): ConnectState | undefined {
  const raw = readText(statePath(env, harness));
  if (raw === undefined) return undefined;
  try {
    const parsed = JSON.parse(raw) as ConnectState;
    // Only ever restore or delete this harness's own config files, from
    // backups inside our backup directory.
    const allowed = new Set(harnessFiles(env, harness));
    const backupDir = join(connectDir(env), "backups");
    const valid =
      parsed &&
      parsed.version === 1 &&
      parsed.harness === harness &&
      Array.isArray(parsed.files) &&
      parsed.files.every(
        (f) =>
          f &&
          typeof f.path === "string" &&
          allowed.has(f.path) &&
          typeof f.existed === "boolean" &&
          typeof f.writtenSha256 === "string" &&
          (f.backup === undefined || (typeof f.backup === "string" && dirname(f.backup) === backupDir)) &&
          (!f.existed || f.backup !== undefined) &&
          (f.mode === undefined || (Number.isInteger(f.mode) && f.mode >= 0 && f.mode <= 0o7777)),
      );
    if (valid) return parsed;
  } catch {
    // fall through
  }
  throw new Error(`${statePath(env, harness)} is not a valid connect state file; move it aside and retry`);
}

function saveState(env: Record<string, string | undefined>, state: ConnectState): void {
  ensurePrivateDir(connectDir(env));
  writeFileAtomic(statePath(env, state.harness), JSON.stringify(state, null, 2) + "\n", 0o600);
}

function timestamp(nowMs: number): string {
  return new Date(nowMs).toISOString().replace(/[:.]/g, "-");
}

// ---------------------------------------------------------------------------
// Plans

interface FileEdit {
  path: string;
  next: string;
  /** The file holds the API key: written 0600. */
  secret: boolean;
}

interface Plan {
  edits: FileEdit[];
  /** Human-readable list of what is set (never the key). */
  summary: string[];
  /** Printed after a successful connect (also on --dry-run). */
  notes: string[];
}

interface PlanContext {
  env: Record<string, string | undefined>;
  origin: string;
  /** Explicit --model, or the --tee default. */
  model?: string;
  tee: boolean;
  hybrid: boolean;
  key: string;
  keyPath: string;
  keyFileExists: boolean;
  /** Content the edit starts from (the pre-connect original on a clean re-run). */
  base: (path: string) => string | undefined;
}

function parseJsonObject(text: string | undefined, path: string): Record<string, unknown> {
  if (text === undefined || text.trim() === "") return {};
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    throw new Error(`${path} is not plain JSON (comments or a syntax error?); fix it or edit it by hand`);
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) throw new Error(`${path} is not a JSON object`);
  return parsed as Record<string, unknown>;
}

function childObject(parent: Record<string, unknown>, key: string, path: string): Record<string, unknown> {
  const v = parent[key];
  if (v === undefined || v === null) {
    const created: Record<string, unknown> = {};
    parent[key] = created;
    return created;
  }
  if (typeof v !== "object" || Array.isArray(v)) throw new Error(`"${key}" in ${path} is not an object; fix it or edit it by hand`);
  return v as Record<string, unknown>;
}

function stripBlocks(text: string): string {
  const out: string[] = [];
  let inside = false;
  for (const line of text.split("\n")) {
    if (!inside && line.startsWith(BLOCK_START)) {
      inside = true;
      continue;
    }
    if (inside) {
      if (line.startsWith(BLOCK_END)) inside = false;
      continue;
    }
    out.push(line);
  }
  return out.join("\n");
}

function withTrailingNewline(text: string): string {
  return text === "" || text.endsWith("\n") ? text : `${text}\n`;
}

function planClaudeCode(ctx: PlanContext): Plan {
  const path = harnessPaths(ctx.env).claudeSettings;
  const obj = parseJsonObject(ctx.base(path), path);
  const env = childObject(obj, "env", path);
  for (const k of CLAUDE_CODE_CONFLICTING_ENV) delete env[k];
  const summary: string[] = [];
  if (ctx.hybrid) {
    env.ANTHROPIC_BASE_URL = HYBRID_PROXY_ORIGIN;
    env.ANTHROPIC_AUTH_TOKEN = HYBRID_PLACEHOLDER_TOKEN;
    summary.push(
      `env.ANTHROPIC_BASE_URL = ${HYBRID_PROXY_ORIGIN} (local hybrid split-routing proxy)`,
      `env.ANTHROPIC_AUTH_TOKEN = ${HYBRID_PLACEHOLDER_TOKEN} (the proxy injects credentials per lane)`,
      "model slots: unchanged (hybrid proxy classifies each turn)",
    );
    const notes: string[] = [];
    notes.push("Restart Claude Code (run: claude) to pick up the new settings.");
    return { edits: [{ path, next: JSON.stringify(obj, null, 2) + "\n", secret: false }], summary, notes };
  }
  if (ctx.tee) {
    env.ANTHROPIC_BASE_URL = PROXY_ORIGIN;
    // malibu proxy replaces any client credential with the saved key (see
    // proxy.ts: a configured apiKey wins); without a saved key it refuses
    // non-mp_ credentials locally, so this value never leaves the machine.
    env.ANTHROPIC_AUTH_TOKEN = TEE_PLACEHOLDER_TOKEN;
    summary.push(
      `env.ANTHROPIC_BASE_URL = ${PROXY_ORIGIN} (local EHBP proxy)`,
      `env.ANTHROPIC_AUTH_TOKEN = ${TEE_PLACEHOLDER_TOKEN} (the proxy adds your key)`,
    );
  } else {
    env.ANTHROPIC_BASE_URL = ctx.origin;
    env.ANTHROPIC_AUTH_TOKEN = ctx.key;
    summary.push(`env.ANTHROPIC_BASE_URL = ${ctx.origin}`, "env.ANTHROPIC_AUTH_TOKEN = <your Malibu key>");
  }
  if (ctx.model !== undefined) {
    for (const slot of CLAUDE_CODE_MODEL_SLOTS) env[slot] = ctx.model;
    summary.push(`env.${CLAUDE_CODE_MODEL_SLOTS.join(", ")} = ${ctx.model}`);
  } else {
    summary.push("model slots: unchanged (Claude Code's own model names are sent to Malibu)");
  }
  const notes: string[] = [];
  if (ctx.env.ANTHROPIC_API_KEY) {
    notes.push(
      "Warning: ANTHROPIC_API_KEY is set in your shell. Unset it before running claude, or Claude Code may also send that key to Malibu.",
    );
  }
  notes.push("Restart Claude Code (run: claude) to pick up the new settings.");
  return { edits: [{ path, next: JSON.stringify(obj, null, 2) + "\n", secret: !ctx.tee }], summary, notes };
}

function planCodex(ctx: PlanContext): Plan {
  const path = harnessPaths(ctx.env).codexConfig;
  const model = ctx.model ?? (ctx.hybrid ? DEFAULT_OPENAI_BASELINE_MODEL : DEFAULT_MODEL);
  const stripped = stripBlocks(ctx.base(path) ?? "");
  const lines = stripped === "" ? [] : stripped.split("\n");
  if (lines.some((l) => /^\s*\[\s*model_providers\s*\.\s*"?malibu"?\s*\]/.test(l))) {
    throw new Error(`${path} already defines [model_providers.malibu]; remove it (or rename it) and run connect again`);
  }
  // Top-level keys must come before the first table, so drop the existing
  // top-level model / model_provider lines (the backup keeps them) and put
  // ours at the top of the file.
  const firstTable = lines.findIndex((l) => /^\s*\[/.test(l));
  const preambleEnd = firstTable === -1 ? lines.length : firstTable;
  const kept = lines.filter((l, i) => i >= preambleEnd || !/^\s*(model|model_provider)\s*=/.test(l));
  while (kept.length > 0 && kept[kept.length - 1] === "") kept.pop();
  const top = [
    `${BLOCK_START} (managed by "malibu connect codex"; undo with "malibu disconnect codex")`,
    `model_provider = "malibu"`,
    `model = ${JSON.stringify(model)}`,
    BLOCK_END,
  ];
  const providerBase = ctx.hybrid ? `${HYBRID_PROXY_ORIGIN}/v1` : `${ctx.origin}/v1`;
  const provider = [
    `${BLOCK_START} provider`,
    "[model_providers.malibu]",
    `name = "Malibu"`,
    `base_url = ${JSON.stringify(providerBase)}`,
    `env_key = "MALIBU_API_KEY"`,
    `env_key_instructions = ${JSON.stringify(`export MALIBU_API_KEY="$(cat ${shellQuote(ctx.keyPath)})"`)}`,
    `wire_api = "responses"`,
    `${BLOCK_END} provider`,
  ];
  const body = kept.length > 0 ? [...top, "", ...kept, "", ...provider] : [...top, "", ...provider];
  const notes: string[] = [];
  if (!ctx.env.MALIBU_API_KEY) {
    notes.push(
      `Codex reads the key from MALIBU_API_KEY. Add this line to your shell startup file (~/.zshrc or ~/.bashrc) and open a new terminal:\n  export MALIBU_API_KEY="$(cat ${shellQuote(ctx.keyPath)} 2>/dev/null)"`,
    );
  }
  notes.push("Run: codex");
  return {
    edits: [{ path, next: body.join("\n") + "\n", secret: false }],
    summary: [`model_provider = "malibu" (${providerBase}, Responses API${ctx.hybrid ? ", local hybrid proxy" : ""})`, `model = ${model}`],
    notes,
  };
}

function planOpenCode(ctx: PlanContext): Plan {
  const paths = harnessPaths(ctx.env);
  const path = paths.opencodeConfig;
  if (!existsSync(path) && existsSync(paths.opencodeJsonc)) {
    throw new Error(`${paths.opencodeJsonc} has comments, which connect does not edit; add the "malibu" provider by hand (see malibu connect --help)`);
  }
  const model = ctx.model ?? DEFAULT_MODEL;
  const base = ctx.base(path);
  const obj = parseJsonObject(base, path);
  if (base === undefined || base.trim() === "") obj.$schema = "https://opencode.ai/config.json";
  const providers = childObject(obj, "provider", path);
  const malibu = childObject(providers, "malibu", path);
  malibu.npm = "@ai-sdk/openai-compatible";
  malibu.name = "Malibu";
  const options = childObject(malibu, "options", path);
  options.baseURL = ctx.tee ? `${PROXY_ORIGIN}/v1` : `${ctx.origin}/v1`;
  options.apiKey = ctx.keyFileExists ? `{file:${ctx.keyPath}}` : "{env:MALIBU_API_KEY}";
  const models = childObject(malibu, "models", path);
  if (models[model] === undefined) models[model] = { name: model };
  obj.model = `malibu/${model}`;
  return {
    edits: [{ path, next: JSON.stringify(obj, null, 2) + "\n", secret: false }],
    summary: [
      `provider.malibu.options.baseURL = ${String(options.baseURL)}`,
      `provider.malibu.options.apiKey = ${String(options.apiKey)}`,
      `model = malibu/${model}`,
    ],
    notes: ["Run: opencode"],
  };
}

/** Sets model.provider / model.default in a Hermes config.yaml without a YAML library. */
export function setHermesModel(text: string, model: string): string {
  const lines = text === "" ? [] : text.replace(/\n$/, "").split("\n");
  const provider = "malibu";
  const def = JSON.stringify(model);
  const idx = lines.findIndex((l) => /^model\s*:/.test(l));
  const block = ["model:", `  provider: ${provider}`, `  default: ${def}`];
  if (idx === -1) {
    while (lines.length > 0 && lines[lines.length - 1] === "") lines.pop();
    return [...lines, ...block].join("\n") + "\n";
  }
  const inline = lines[idx]!.replace(/^model\s*:/, "").replace(/(^|\s)#.*$/, "").trim();
  if (inline !== "") {
    lines.splice(idx, 1, ...block);
    return lines.join("\n") + "\n";
  }
  let end = idx + 1;
  while (end < lines.length && (lines[end] === "" || /^[ \t]/.test(lines[end]!))) end++;
  const firstChild = lines.slice(idx + 1, end).find((l) => l.trim() !== "" && !l.trim().startsWith("#"));
  const indent = firstChild ? /^[ \t]*/.exec(firstChild)![0] : "  ";
  const set = (key: string, value: string) => {
    const re = new RegExp(`^${indent}${key}\\s*:`);
    for (let i = idx + 1; i < end; i++) {
      if (re.test(lines[i]!)) {
        lines[i] = `${indent}${key}: ${value}`;
        return;
      }
    }
    lines.splice(idx + 1, 0, `${indent}${key}: ${value}`);
    end++;
  };
  set("default", def);
  set("provider", provider);
  return lines.join("\n") + "\n";
}

function planHermes(ctx: PlanContext): Plan {
  const paths = harnessPaths(ctx.env);
  const model = ctx.model ?? DEFAULT_MODEL;
  const baseURL = ctx.tee ? `${PROXY_ORIGIN}/v1` : `${ctx.origin}/v1`;
  const envText = stripBlocks(ctx.base(paths.hermesEnv) ?? "").replace(/\n+$/, "");
  const envBlock = [
    `${BLOCK_START} (managed by "malibu connect hermes"; undo with "malibu disconnect hermes")`,
    // Unquoted is safe only because readKey admits [A-Za-z0-9_.-] keys
    // (validApiKeyShape); the connect tests pin a newline key being refused.
    `MALIBU_API_KEY=${ctx.key}`,
    `MALIBU_BASE_URL=${baseURL}`,
    BLOCK_END,
  ].join("\n");
  const nextEnv = (envText === "" ? "" : `${envText}\n\n`) + envBlock + "\n";
  const nextConfig = setHermesModel(ctx.base(paths.hermesConfig) ?? "", model);
  const notes: string[] = [];
  if (!existsSync(paths.hermesPluginDir)) {
    notes.push(
      "Install the Malibu plugin for Hermes (needs Hermes 0.22.5 or later):\n  hermes plugins install https://github.com/malibu-integrations/hermes-malibu",
    );
  }
  notes.push("Run: hermes");
  return {
    edits: [
      { path: paths.hermesEnv, next: nextEnv, secret: true },
      { path: paths.hermesConfig, next: withTrailingNewline(nextConfig), secret: false },
    ],
    summary: [
      "MALIBU_API_KEY = <your Malibu key>",
      `MALIBU_BASE_URL = ${baseURL}${ctx.tee ? " (local EHBP proxy)" : ""}`,
      `model.provider = malibu, model.default = ${model}`,
    ],
    notes,
  };
}

function cursorSteps(origin: string, model: string, keyPath: string): string {
  const copy = process.platform === "darwin" ? `pbcopy < ${shellQuote(keyPath)}` : `cat ${shellQuote(keyPath)}`;
  return [
    "Cursor keeps its model settings in an internal database, so connect does not edit them.",
    "Enter these by hand in Cursor > Settings > Models:",
    "",
    `  1. API Keys > OpenAI API Key: your Malibu key. Copy it with: ${copy}`,
    `  2. Turn on "Override OpenAI Base URL" and enter: ${origin}/v1`,
    `  3. Add a custom model: ${model}`,
    "     For Claude models use the anthropic/ prefix (for example anthropic/claude-sonnet-5.5),",
    "     so Cursor sends them to Malibu.",
    "",
    'To undo: turn off "Override OpenAI Base URL" and remove the key and model in the same screen.',
    "",
  ].join("\n");
}

const PLANNERS: Record<Exclude<Harness, "cursor">, (ctx: PlanContext) => Plan> = {
  "claude-code": planClaudeCode,
  codex: planCodex,
  opencode: planOpenCode,
  hermes: planHermes,
};

/** The key from MALIBU_API_KEY or the key file; anything not shaped like a key (newlines, '#') is ignored. */
function readKey(env: Record<string, string | undefined>): string | undefined {
  const fromEnv = env.MALIBU_API_KEY?.trim();
  if (fromEnv) return validApiKeyShape(fromEnv) ? fromEnv : undefined;
  const key = readText(malibuApiKeyPath(env))?.trim();
  return key && validApiKeyShape(key) ? key : undefined;
}

/** Harnesses with a connect record, for logout's warning. */
export function connectBackupDir(env: Record<string, string | undefined>): string {
  return join(connectDir(env), "backups");
}

/** *.before-disconnect copies kept by disconnect (they may hold the key). */
export function keptCopies(env: Record<string, string | undefined>): string[] {
  const dir = connectBackupDir(env);
  try {
    return readdirSync(dir)
      .filter((f) => f.endsWith(".before-disconnect"))
      .map((f) => join(dir, f));
  } catch {
    return [];
  }
}

export function connectedHarnesses(env: Record<string, string | undefined>): Harness[] {
  return HARNESSES.filter((h) => h !== "cursor" && existsSync(statePath(env, h)));
}

export async function runMalibuConnectCli(args: readonly string[], io: ConnectIO): Promise<number> {
  let parsed: ParsedConnectArgs;
  try {
    parsed = parseConnectArgs(args, true);
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n\n${CONNECT_USAGE}`);
    return 2;
  }
  if (parsed.help) {
    io.stdout(CONNECT_USAGE);
    return 0;
  }
  const harness = parsed.harness!;
  const env = io.env ?? {};
  let origin: string;
  try {
    origin = resolveOrigin(parsed.url, env);
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n`);
    return 2;
  }

  if (parsed.hybridPolicy !== undefined && !parsed.hybrid) {
    io.stderr("Error: --hybrid-policy requires --hybrid.\n");
    return 2;
  }
  if (parsed.hybrid && parsed.tee) {
    io.stderr("Error: --hybrid cannot be combined with --tee.\n");
    return 2;
  }
  if (parsed.hybrid && harness !== "claude-code" && harness !== "codex") {
    io.stderr(`Error: --hybrid is supported only for claude-code and codex (not ${harness}).\n`);
    return 2;
  }

  if (parsed.tee) {
    if (harness === "codex") {
      io.stderr(
        "Error: --tee is not supported for codex: Codex only speaks the Responses API, and the local EHBP proxy seals Chat Completions and Anthropic Messages only.\n",
      );
      return 2;
    }
    if (harness === "cursor") {
      io.stderr("Error: --tee is not supported for cursor: Cursor sends custom-base-URL requests from its own servers, which cannot reach a proxy on 127.0.0.1.\n");
      return 2;
    }
    if (parsed.model !== undefined && !parsed.model.endsWith("-tee")) {
      io.stderr(`Error: --tee needs a -tee model (for example ${DEFAULT_TEE_MODEL}); ${parsed.model} has no attested TEE route.\n`);
      return 2;
    }
  }
  const model = parsed.tee ? (parsed.model ?? DEFAULT_TEE_MODEL) : parsed.model;
  const keyPath = malibuApiKeyPath(env);

  if (harness === "cursor") {
    // "malibu/auto" is the same auto-router preset as "auto", without clashing
    // with Cursor's own built-in "Auto" model.
    io.stdout(cursorSteps(origin, model ?? "malibu/auto", keyPath));
    return 0;
  }

  const key = readKey(env);
  if (!key) {
    io.stderr(`Error: no valid Malibu API key found. Run "malibu login" first (or set MALIBU_API_KEY).\n`);
    return 1;
  }

  const fileKey = readText(keyPath)?.trim();
  if (env.MALIBU_API_KEY?.trim() && fileKey && fileKey !== key) {
    io.stderr(
      `Warning: MALIBU_API_KEY differs from the key saved in ${keyPath}; using MALIBU_API_KEY. Run "malibu login --force" to save it, so every harness uses the same key.\n`,
    );
  }

  let state: ConnectState | undefined;
  try {
    state = loadState(env, harness);
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n`);
    return 1;
  }
  const prior = new Map((state?.files ?? []).map((f) => [f.path, f]));
  // On a re-run over files connect wrote and nobody changed since, start from
  // the pre-connect original so the result does not depend on earlier runs.
  // A file edited since the last connect is merged as it is now, and the
  // pre-connect backup is kept on purpose: disconnect always returns to the
  // state before Malibu was connected (never to a copy that already holds
  // Malibu settings or the key), and keeps the edited file as
  // *.before-disconnect.
  const rawBase = (path: string): string | undefined => {
    const current = readText(path);
    const entry = prior.get(path);
    if (!entry || current === undefined || sha256(current) !== entry.writtenSha256) return current;
    if (!entry.existed) return undefined;
    return entry.backup !== undefined ? readText(entry.backup) : current;
  };
  // Windows editors and PowerShell 5.1 can save UTF-8 with a byte order mark,
  // which breaks JSON.parse and the line-based Codex and Hermes edits.
  const base = (path: string): string | undefined => rawBase(path)?.replace(/^\uFEFF/, "");

  let plan: Plan;
  try {
    plan = PLANNERS[harness]({
      env,
      origin,
      model,
      tee: parsed.tee,
      hybrid: parsed.hybrid,
      key,
      keyPath,
      // Reference the key file only when it holds the key being used, so every
      // harness authenticates with the same key.
      keyFileExists: readText(keyPath)?.trim() === key,
      base,
    });
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n`);
    return 1;
  }

  const teeNote = parsed.tee
    ? [`Start the local EHBP proxy and keep it running while you work:\n  malibu proxy        (or: npx @malibu-ai/sdk proxy)`]
    : parsed.hybrid
      ? [`Start the local hybrid proxy and keep it running while you work:\n  malibu proxy --hybrid --hybrid-policy ${parsed.hybridPolicy ?? "balanced"}`]
      : [];

  const hybridCfgPath = hybridConfigPath(env);
  const hybridPolicy: HybridPolicy = parsed.hybridPolicy ?? "balanced";
  const hybridMalibuModel =
    parsed.model && (parsed.model === "auto" || parsed.model.toLowerCase().startsWith("malibu/"))
      ? parsed.model
      : DEFAULT_HYBRID_MALIBU_MODEL;

  if (parsed.dryRun) {
    const lines = [`Dry run: malibu connect ${harness} would change:`];
    for (const e of plan.edits) {
      const current = readText(e.path);
      lines.push(`  ${e.path} (${current === undefined ? "new file" : current === e.next ? "already up to date" : "update"})`);
    }
    if (parsed.hybrid) {
      lines.push(`  ${hybridCfgPath} (hybrid config, mode 0600, no keys)`);
    }
    lines.push("Settings:", ...plan.summary.map((s) => `  ${s}`), "Nothing was written.", "");
    io.stdout(lines.join("\n"));
    return 0;
  }

  const now = (io.now ?? Date.now)();
  const ts = timestamp(now);
  const backupDir = join(connectDir(env), "backups");
  const files: StateFile[] = [];
  try {
    ensurePrivateDir(backupDir);
    // Phase 1: back up, then record each file with the hash of what is on
    // disk now (or the previous run's hash), so a write that fails below
    // leaves a state that still matches the files.
    for (const e of plan.edits) {
      const existing = prior.get(e.path);
      if (existing) {
        files.push({ ...existing });
        continue;
      }
      const current = readText(e.path);
      if (current === undefined) {
        files.push({ path: e.path, existed: false, writtenSha256: "" });
        continue;
      }
      const backup = join(backupDir, `${harness}-${basename(e.path)}-${ts}.bak`);
      writeFileAtomic(backup, readFileSync(e.path), 0o600);
      files.push({ path: e.path, existed: true, backup, mode: statSync(e.path).mode & 0o7777, writtenSha256: sha256(current) });
    }
    // Keep files an earlier run touched that this plan no longer edits.
    for (const f of state?.files ?? []) if (!files.some((x) => x.path === f.path)) files.push(f);
    const record = (): void =>
      saveState(env, {
        version: 1,
        harness,
        connectedAt: state?.connectedAt ?? new Date(now).toISOString(),
        model,
        tee: parsed.tee,
        files,
      });
    record();
    // Phase 2: write each file, then record its new hash.
    for (const e of plan.edits) {
      const entry = files.find((f) => f.path === e.path)!;
      if (readText(e.path) !== e.next) {
        mkdirSync(dirname(e.path), { recursive: true });
        const mode = entry.existed && entry.mode !== undefined ? (e.secret ? entry.mode & 0o700 : entry.mode) : 0o600;
        writeFileAtomic(e.path, e.next, mode);
      }
      entry.writtenSha256 = sha256(e.next);
      record();
    }
    if (parsed.hybrid) {
      ensurePrivateDir(malibuConfigDir(env));
      const cfg = {
        version: 1,
        harness,
        policy: hybridPolicy,
        malibuModel: hybridMalibuModel,
        port: DEFAULT_HYBRID_PROXY_PORT,
        updatedAt: new Date(now).toISOString(),
      };
      writeFileAtomic(hybridCfgPath, JSON.stringify(cfg, null, 2) + "\n", 0o600);
    }
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n`);
    return 1;
  }

  const symlinkedSecrets = plan.edits.filter((e) => {
    try {
      return e.secret && lstatSync(e.path).isSymbolicLink();
    } catch {
      return false;
    }
  });
  const symlinkNotes = symlinkedSecrets.map(
    (e) =>
      `Warning: ${e.path} is a symlink, so your Malibu key was written to ${realpathSync(e.path)}. If that file is in a dotfiles repository, keep it out of version control or run "malibu disconnect ${harness}".`,
  );
  const out = [
    `Connected ${harness} to Malibu${parsed.tee ? " through the local EHBP proxy" : parsed.hybrid ? " through the local hybrid proxy" : ""}.`,
    ...plan.edits.map((e) => `  updated ${e.path}`),
    ...(parsed.hybrid ? [`  updated ${hybridCfgPath} (mode 0600, no keys)`] : []),
    ...plan.summary.map((s) => `  ${s}`),
    `Backups: ${backupDir}. Undo with: malibu disconnect ${harness}`,
    "",
    ...symlinkNotes,
    ...teeNote,
    ...plan.notes,
    "",
  ];
  io.stdout(out.join("\n"));
  return 0;
}

export async function runMalibuDisconnectCli(args: readonly string[], io: ConnectIO): Promise<number> {
  let parsed: ParsedConnectArgs;
  try {
    parsed = parseConnectArgs(args, false);
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n\n${CONNECT_USAGE}`);
    return 2;
  }
  if (parsed.help) {
    io.stdout(CONNECT_USAGE);
    return 0;
  }
  const harness = parsed.harness!;
  const env = io.env ?? {};
  if (harness === "cursor") {
    io.stdout(
      'Nothing to undo: connect did not change Cursor. In Cursor > Settings > Models, turn off "Override OpenAI Base URL" and remove the Malibu key and model.\n',
    );
    return 0;
  }
  let state: ConnectState | undefined;
  try {
    state = loadState(env, harness);
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n`);
    return 1;
  }
  if (!state) {
    io.stdout(`${harness} is not connected (no record in ${connectDir(env)}).\n`);
    return 0;
  }
  const ts = timestamp((io.now ?? Date.now)());
  const backupDir = join(connectDir(env), "backups");
  const lines: string[] = [];
  const missing = state.files.find((f) => f.existed && (f.backup === undefined || !existsSync(f.backup)));
  if (missing) {
    io.stderr(`Error: the backup of ${missing.path} is missing (${missing.backup ?? "not recorded"}); nothing was restored.\n`);
    return 1;
  }
  let remaining = [...state.files];
  try {
    for (const f of state.files) {
      const current = readText(f.path);
      // Already back to its pre-connect state (for example a retry after a
      // disconnect that stopped part-way): nothing to keep aside.
      const alreadyRestored = f.existed ? current !== undefined && current === readText(f.backup!) : current === undefined;
      if (current !== undefined && !alreadyRestored && sha256(current) !== f.writtenSha256) {
        ensurePrivateDir(backupDir);
        const keep = join(backupDir, `${harness}-${basename(f.path)}-${ts}.before-disconnect`);
        writeFileAtomic(keep, readFileSync(f.path), 0o600);
        lines.push(
          `  ${f.path} changed after connect; your current version is saved as ${keep} (mode 0600; it may contain your Malibu key, so delete it when you no longer need it)`,
        );
      }
      if (f.existed) {
        const bytes = readFileSync(f.backup!);
        mkdirSync(dirname(f.path), { recursive: true });
        writeFileAtomic(f.path, bytes, f.mode ?? 0o600);
        if (f.mode !== undefined && process.platform !== "win32") chmodSync(f.path, f.mode);
        lines.push(`  restored ${f.path}`);
      } else {
        rmSync(f.path, { force: true });
        lines.push(`  removed ${f.path} (connect created it)`);
      }
      // Drop each file from the record as soon as it is restored, so a retry
      // after a failure part-way never touches it again.
      // Record first, then delete the backup, so an interruption in between
      // never leaves a state that points at a deleted backup.
      remaining = remaining.filter((x) => x.path !== f.path);
      if (remaining.length > 0) saveState(env, { ...state, files: remaining });
      else rmSync(statePath(env, harness), { force: true });
      if (f.backup) rmSync(f.backup, { force: true });
    }
    rmSync(statePath(env, harness), { force: true });
    if (readHybridConfig(env)?.harness === harness) {
      const hcp = hybridConfigPath(env);
      rmSync(hcp, { force: true });
      lines.push(`  removed ${hcp} (hybrid config for ${harness})`);
    }
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n${lines.join("\n")}\n`);
    return 1;
  }
  io.stdout([`Disconnected ${harness} from Malibu.`, ...lines, `Your key is still saved; revoke it at ${CONSOLE_KEYS_URL} or run "malibu logout".`, ""].join("\n"));
  return 0;
}
