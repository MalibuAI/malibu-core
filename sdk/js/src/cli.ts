import { type AttestationPolicy } from "./attestation.js";
import { DEFAULT_DISCOVERY_TIMEOUT_MS, DEFAULT_MALIBU_ORIGIN } from "./key-manager.js";
import {
  renderProofCard,
  verifyMalibuProof,
  type VerifyMalibuProofOptions,
} from "./proof.js";
import { connectBackupDir, connectedHarnesses, keptCopies, runMalibuConnectCli, runMalibuDisconnectCli } from "./connect.js";
import { HybridUsageStore, renderHybridUsageTable, summarizeHybridUsage } from "./hybrid-router.js";
import { runMalibuLoginCli, runMalibuLogoutCli } from "./login.js";
import { runMalibuProxyCli } from "./proxy-cli.js";
import { runMalibuSellCli } from "./sell.js";

export interface CliRunIO {
  readonly stdout: (text: string) => void;
  readonly stderr: (text: string) => void;
  readonly isTTY?: boolean;
  readonly env?: Record<string, string | undefined>;
  readonly fetch?: typeof globalThis.fetch;
  readonly nowMs?: number;
  readonly prompt?: (question: string) => Promise<string>;
}

const USAGE = `Usage:
  malibu login [--key-stdin] [--no-browser] [--force]
  malibu connect <claude-code|codex|cursor|opencode|hermes> [--model auto|<id>] [--tee] [--hybrid] [--dry-run]
  malibu disconnect <harness>
  malibu logout
  malibu verify [options]
  malibu sell --provider <id> --key-env <ENV_VAR> [options]
  malibu proxy [options]
  malibu usage [--days <n>] [--json] [--reset]

Commands:
  login       Sign in through your browser and save an API key (0600) for the other commands
  connect     Point a coding harness at Malibu (backs up every file it changes)
  disconnect  Restore the harness config that connect backed up
  logout      Delete the saved API key file
  verify      Verify live Intel TDX DCAP attestation, RTMR0-3 replay, and EHBP key binding
  sell        Check a provider key locally (--check-only) or list offers on Malibu Earn
  proxy       Local 127.0.0.1 proxy for EHBP TEE routing (or --hybrid BYOK split-routing)
  usage       Show or reset local hybrid split-routing usage and estimated savings

Run "malibu <command> --help" for command options.

Verify options:
  --url, --base-url <url>            Gateway origin (default: MALIBU_BASE_URL or ${DEFAULT_MALIBU_ORIGIN})
  --json                             Emit structured JSON report instead of terminal card
  --no-color                         Disable ANSI colors (also respects NO_COLOR)
  --no-account                       Skip balance, activity and receipt lookups even if MALIBU_API_KEY is set
  --timeout-ms <ms>                  Per-request timeout in ms (default: ${DEFAULT_DISCOVERY_TIMEOUT_MS})
  --expected-compose-hash <hex64>    Fail unless RTMR3 compose_hash equals this 64-hex digest
  --expected-mrtd <hex96>            Fail unless quote MRTD equals this 96-hex digest
  --expected-rtmr3 <hex96>           Fail unless quote RTMR3 equals this 96-hex digest
  --expected-mrconfigid <hex96>      Fail unless quote MRCONFIGID equals this 96-hex digest
  --require-image-pins               Fail unless MRTD and RTMR0-2 match MALIBU_TEE_IMAGE_PINS
  --require-app-identity             Fail unless Malibu's app identity matches (image + app-id + KMS; survives releases)
  -h, --help                         Show this help message
`;

interface ParsedVerifyArgs {
  readonly help: boolean;
  readonly json: boolean;
  readonly noColor: boolean;
  readonly noAccount: boolean;
  readonly baseURL?: string;
  readonly timeoutMs?: number;
  readonly expectedComposeHash?: string;
  readonly expectedMrtd?: string;
  readonly expectedRtmr3?: string;
  readonly expectedMrConfigId?: string;
  readonly requireImagePins: boolean;
  readonly requireAppIdentity: boolean;
}

function parseVerifyArgs(args: readonly string[]): ParsedVerifyArgs {
  let help = false;
  let json = false;
  let noColor = false;
  let noAccount = false;
  let requireImagePins = false;
  let requireAppIdentity = false;
  let baseURL: string | undefined;
  let timeoutMs: number | undefined;
  let expectedComposeHash: string | undefined;
  let expectedMrtd: string | undefined;
  let expectedRtmr3: string | undefined;
  let expectedMrConfigId: string | undefined;

  const takeValue = (flag: string, idx: number): string => {
    const next = args[idx + 1];
    if (next === undefined || next.startsWith("-")) {
      throw new Error(`missing value for ${flag}`);
    }
    return next;
  };

  for (let i = 0; i < args.length; i++) {
    const arg = args[i]!;
    if (arg === "-h" || arg === "--help") {
      help = true;
    } else if (arg === "--json") {
      json = true;
    } else if (arg === "--no-color") {
      noColor = true;
    } else if (arg === "--no-account") {
      noAccount = true;
    } else if (arg === "--url" || arg === "--base-url") {
      baseURL = takeValue(arg, i);
      i++;
    } else if (arg === "--timeout-ms") {
      const raw = takeValue(arg, i);
      const parsed = Number(raw);
      if (!Number.isInteger(parsed) || parsed < 100 || parsed > 120_000) {
        throw new Error("--timeout-ms must be an integer in [100, 120000]");
      }
      timeoutMs = parsed;
      i++;
    } else if (arg === "--expected-compose-hash") {
      expectedComposeHash = takeValue(arg, i);
      i++;
    } else if (arg === "--expected-mrtd") {
      expectedMrtd = takeValue(arg, i);
      i++;
    } else if (arg === "--expected-rtmr3") {
      expectedRtmr3 = takeValue(arg, i);
      i++;
    } else if (arg === "--expected-mrconfigid") {
      expectedMrConfigId = takeValue(arg, i);
      i++;
    } else if (arg === "--require-image-pins") {
      requireImagePins = true;
    } else if (arg === "--require-app-identity") {
      requireAppIdentity = true;
    } else {
      throw new Error(`unknown option: ${arg}`);
    }
  }

  return {
    help,
    json,
    noColor,
    noAccount,
    requireImagePins,
    requireAppIdentity,
    baseURL,
    timeoutMs,
    expectedComposeHash,
    expectedMrtd,
    expectedRtmr3,
    expectedMrConfigId,
  };
}

const USAGE_CMD_HELP = `Usage:
  malibu usage [--days <n>] [--json] [--reset]

Reads aggregate metrics from ~/.config/malibu/hybrid-usage.jsonl (honoring
XDG_CONFIG_HOME). No prompts, responses, or API keys are stored there.

Options:
  --days <n>   Include only records from the last <n> days
  --json       Emit structured JSON summary
  --reset      Delete the local usage ledger
  -h, --help   Show this help
`;

function runMalibuUsageCli(args: readonly string[], io: CliRunIO): number {
  let days: number | undefined;
  let json = false;
  let reset = false;
  let help = false;
  for (let i = 0; i < args.length; i++) {
    const a = args[i]!;
    if (a === "-h" || a === "--help") help = true;
    else if (a === "--json") json = true;
    else if (a === "--reset") reset = true;
    else if (a === "--days") {
      const v = args[i + 1];
      if (v === undefined || v.startsWith("-")) {
        io.stderr(`Error: missing value for --days\n\n${USAGE_CMD_HELP}`);
        return 2;
      }
      const parsed = Number(v);
      if (!Number.isFinite(parsed) || parsed <= 0) {
        io.stderr(`Error: --days must be a positive number\n\n${USAGE_CMD_HELP}`);
        return 2;
      }
      days = parsed;
      i++;
    } else {
      io.stderr(`Error: unknown option: ${a}\n\n${USAGE_CMD_HELP}`);
      return 2;
    }
  }
  if (help) {
    io.stdout(USAGE_CMD_HELP);
    return 0;
  }
  const store = new HybridUsageStore(io.env ?? {});
  if (reset) {
    store.reset();
    if (json) io.stdout(JSON.stringify({ reset: true, path: store.path }) + "\n");
    else io.stdout(`Reset hybrid usage ledger (${store.path}).\n`);
    return 0;
  }
  const nowMs = io.nowMs ?? Date.now();
  const sinceMs = days !== undefined ? nowMs - days * 86_400_000 : undefined;
  const summary = summarizeHybridUsage(store.readAll(), { sinceMs });
  if (json) io.stdout(JSON.stringify(summary, null, 2) + "\n");
  else io.stdout(renderHybridUsageTable(summary) + "\n");
  return 0;
}

export async function runMalibuCli(
  argv: readonly string[],
  io: CliRunIO = {
    stdout: (s) => process.stdout.write(s),
    stderr: (s) => process.stderr.write(s),
    isTTY: Boolean(process.stdout.isTTY),
    env: process.env,
  },
): Promise<number> {
  const env = io.env ?? {};
  const cmd = argv[0];

  if (!cmd || cmd === "-h" || cmd === "--help") {
    io.stdout(USAGE);
    return 0;
  }

  if (cmd === "login") {
    return runMalibuLoginCli(argv.slice(1), { stdout: io.stdout, stderr: io.stderr, env, fetch: io.fetch });
  }

  if (cmd === "logout") {
    return runMalibuLogoutCli(argv.slice(1), { stdout: io.stdout, stderr: io.stderr, env, connected: connectedHarnesses(env), backupDir: connectBackupDir(env), keptCopies: keptCopies(env) });
  }

  if (cmd === "connect") {
    return runMalibuConnectCli(argv.slice(1), { stdout: io.stdout, stderr: io.stderr, env });
  }

  if (cmd === "disconnect") {
    return runMalibuDisconnectCli(argv.slice(1), { stdout: io.stdout, stderr: io.stderr, env });
  }

  if (cmd === "sell") {
    return runMalibuSellCli(argv.slice(1), io);
  }

  if (cmd === "proxy") {
    return runMalibuProxyCli(argv.slice(1), { stdout: io.stdout, stderr: io.stderr, env, fetch: io.fetch });
  }

  if (cmd === "usage") {
    return runMalibuUsageCli(argv.slice(1), io);
  }

  if (cmd !== "verify") {
    io.stderr(`Unknown command: ${cmd}\n\n${USAGE}`);
    return 2;
  }

  let parsed: ParsedVerifyArgs;
  try {
    parsed = parseVerifyArgs(argv.slice(1));
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n\n${USAGE}`);
    return 2;
  }

  if (parsed.help) {
    io.stdout(USAGE);
    return 0;
  }

  const attestationPolicy: AttestationPolicy = {};
  if (parsed.expectedMrtd !== undefined) attestationPolicy.expectedMrtd = parsed.expectedMrtd;
  if (parsed.expectedRtmr3 !== undefined) attestationPolicy.expectedRtmr3 = parsed.expectedRtmr3;

  const verifyOptions: VerifyMalibuProofOptions = {
    baseURL: parsed.baseURL ?? env.MALIBU_BASE_URL ?? DEFAULT_MALIBU_ORIGIN,
    attestationPolicy,
    expectedComposeHash: parsed.expectedComposeHash,
    expectedMrConfigId: parsed.expectedMrConfigId,
    requireImagePins: parsed.requireImagePins,
    requireAppIdentity: parsed.requireAppIdentity,
    timeoutMs: parsed.timeoutMs,
    apiKey: parsed.noAccount ? undefined : env.MALIBU_API_KEY,
    fetch: io.fetch,
    nowMs: io.nowMs,
  };

  try {
    const report = await verifyMalibuProof(verifyOptions);
    if (parsed.json) {
      io.stdout(JSON.stringify(report, null, 2) + "\n");
    } else {
      const hasNoColorEnv =
        Object.prototype.hasOwnProperty.call(env, "NO_COLOR") && env.NO_COLOR !== undefined;
      const color = !parsed.noColor && !hasNoColorEnv && Boolean(io.isTTY);
      io.stdout(renderProofCard(report, { color }) + "\n");
    }
    return report.valid ? 0 : 1;
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err);
    if (parsed.json) {
      io.stdout(JSON.stringify({ valid: false, reasons: [message] }, null, 2) + "\n");
    } else {
      io.stderr(`Verification failed: ${message}\n`);
    }
    return 1;
  }
}
