import { type AttestationPolicy, MALIBU_TEE_APP_IDENTITY } from "./attestation.js";
import {
  DEFAULT_ANTHROPIC_ORIGIN,
  DEFAULT_OPENAI_ORIGIN,
  type HybridByokProviderMode,
  type HybridProxy,
  startHybridProxy,
} from "./hybrid-proxy.js";
import {
  DEFAULT_HYBRID_MALIBU_MODEL,
  DEFAULT_HYBRID_PROXY_PORT,
  HYBRID_POLICIES,
  type HybridPolicy,
  readHybridConfig,
} from "./hybrid-router.js";
import { DEFAULT_MALIBU_ORIGIN, parseAndValidateOrigin } from "./key-manager.js";
import {
  DEFAULT_PROXY_PORT,
  type MalibuProxy,
  readMalibuApiKeyFile,
  startMalibuProxy,
} from "./proxy.js";

export interface ProxyCliIO {
  readonly stdout: (text: string) => void;
  readonly stderr: (text: string) => void;
  readonly env?: Record<string, string | undefined>;
  readonly fetch?: typeof globalThis.fetch;
  /** Resolves when the proxy should stop (default: SIGINT or SIGTERM). */
  readonly untilShutdown?: (proxy: MalibuProxy | HybridProxy) => Promise<void>;
}

export const PROXY_USAGE = `Usage:
  malibu proxy [options]

Runs a local proxy on 127.0.0.1 that seals every request with RFC 9458 EHBP to
a TEE route whose Intel TDX attestation it verifies itself, so tools that speak
plain OpenAI or Anthropic HTTP get end-to-end encryption. Requests are never
sent unsealed: models without an attested TEE route are refused.

With --hybrid, runs the separate opt-in local split-routing proxy (default port
${DEFAULT_HYBRID_PROXY_PORT}) that keeps commercial BYOK traffic directly between
this machine and Anthropic/OpenAI while routing fast slots and routine turns to
Malibu. Consumer OAuth tokens are never collected or proxied.

Options:
  --port <n>               Port on 127.0.0.1 (default: ${DEFAULT_PROXY_PORT}; ${DEFAULT_HYBRID_PROXY_PORT} with --hybrid)
  --host <addr>            127.0.0.1 (default) or ::1; other addresses are refused
  --url <origin>           Malibu gateway (default: MALIBU_BASE_URL or ${DEFAULT_MALIBU_ORIGIN})
  --hardware-only          Check the TDX quote and key binding only, without
                           Malibu's app identity (incompatible with --hybrid)
  --timeout-ms <ms>        Key and attestation discovery timeout (default: 10000)
  --quiet                  Do not log one line per request
  -h, --help               Show this help

Hybrid options (require --hybrid):
  --hybrid                             Run local BYOK + Malibu split-routing proxy
  --byok-provider <anthropic|openai|auto>
                                       Force BYOK provider or infer from route (default: auto)
  --malibu-model <id>                  Target Malibu model for auto-offloaded turns (default: ${DEFAULT_HYBRID_MALIBU_MODEL})
  --hybrid-policy <balanced|conservative|aggressive>
                                       Split-routing policy (default: balanced)
  --anthropic-url <url>                Anthropic API origin (default: ${DEFAULT_ANTHROPIC_ORIGIN})
  --openai-url <url>                   OpenAI API origin (default: ${DEFAULT_OPENAI_ORIGIN})
  --fallback-to-malibu                 Fall back to Malibu if a BYOK key is missing (default: fail 401)

API key: MALIBU_API_KEY, else $XDG_CONFIG_HOME/malibu/api_key (default
~/.config/malibu/api_key). With --hybrid, BYOK keys are read from
ANTHROPIC_API_KEY and OPENAI_API_KEY in the environment and never printed.

Claude Code (set every model slot to a TEE model):
  ANTHROPIC_BASE_URL=http://127.0.0.1:${DEFAULT_PROXY_PORT} ANTHROPIC_AUTH_TOKEN=unused \\
  ANTHROPIC_MODEL=<tee-model> ANTHROPIC_SMALL_FAST_MODEL=<tee-model> \\
  ANTHROPIC_DEFAULT_HAIKU_MODEL=<tee-model> ANTHROPIC_DEFAULT_SONNET_MODEL=<tee-model> \\
  ANTHROPIC_DEFAULT_OPUS_MODEL=<tee-model> claude
OpenAI-compatible tools:
  base URL http://127.0.0.1:${DEFAULT_PROXY_PORT}/v1, any API key, a TEE model
`;

interface ParsedProxyArgs {
  help: boolean;
  port?: number;
  host: string;
  url?: string;
  hardwareOnly: boolean;
  timeoutMs?: number;
  quiet: boolean;
  hybrid: boolean;
  byokProvider?: HybridByokProviderMode;
  malibuModel?: string;
  hybridPolicy?: HybridPolicy;
  anthropicUrl?: string;
  openaiUrl?: string;
  fallbackToMalibu: boolean;
}

function parseProxyArgs(args: readonly string[]): ParsedProxyArgs {
  const out: ParsedProxyArgs = {
    help: false,
    host: "127.0.0.1",
    hardwareOnly: false,
    quiet: false,
    hybrid: false,
    fallbackToMalibu: false,
  };
  const value = (flag: string, i: number): string => {
    const v = args[i + 1];
    if (v === undefined || v.startsWith("-")) throw new Error(`missing value for ${flag}`);
    return v;
  };
  const intArg = (flag: string, raw: string, min: number, max: number): number => {
    if (!/^\d+$/.test(raw)) throw new Error(`${flag} must be an integer`);
    const n = Number(raw);
    if (n < min || n > max) throw new Error(`${flag} must be between ${min} and ${max}`);
    return n;
  };
  for (let i = 0; i < args.length; i++) {
    const a = args[i]!;
    switch (a) {
      case "-h":
      case "--help":
        out.help = true;
        break;
      case "--port":
        out.port = intArg(a, value(a, i), 1, 65535);
        i++;
        break;
      case "--host":
        out.host = value(a, i);
        i++;
        break;
      case "--url":
      case "--base-url":
        out.url = value(a, i);
        i++;
        break;
      case "--hardware-only":
        out.hardwareOnly = true;
        break;
      case "--timeout-ms":
        out.timeoutMs = intArg(a, value(a, i), 1000, 600000);
        i++;
        break;
      case "--quiet":
        out.quiet = true;
        break;
      case "--hybrid":
        out.hybrid = true;
        break;
      case "--byok-provider": {
        const v = value(a, i).toLowerCase();
        if (v !== "anthropic" && v !== "openai" && v !== "auto") {
          throw new Error("--byok-provider must be anthropic, openai, or auto");
        }
        out.byokProvider = v;
        i++;
        break;
      }
      case "--malibu-model":
        out.malibuModel = value(a, i);
        i++;
        break;
      case "--hybrid-policy": {
        const v = value(a, i).toLowerCase();
        if (!(HYBRID_POLICIES as readonly string[]).includes(v)) {
          throw new Error(`--hybrid-policy must be one of ${HYBRID_POLICIES.join(", ")}`);
        }
        out.hybridPolicy = v as HybridPolicy;
        i++;
        break;
      }
      case "--anthropic-url":
        out.anthropicUrl = value(a, i);
        i++;
        break;
      case "--openai-url":
        out.openaiUrl = value(a, i);
        i++;
        break;
      case "--fallback-to-malibu":
        out.fallbackToMalibu = true;
        break;
      default:
        throw new Error(`unknown option: ${a}`);
    }
  }
  return out;
}

function defaultUntilShutdown(): Promise<void> {
  return new Promise((resolve) => {
    const stop = () => {
      process.off("SIGINT", stop);
      process.off("SIGTERM", stop);
      resolve();
    };
    process.on("SIGINT", stop);
    process.on("SIGTERM", stop);
  });
}

export async function runMalibuProxyCli(args: readonly string[], io: ProxyCliIO): Promise<number> {
  let parsed: ParsedProxyArgs;
  try {
    parsed = parseProxyArgs(args);
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n\n${PROXY_USAGE}`);
    return 2;
  }
  if (parsed.help) {
    io.stdout(PROXY_USAGE);
    return 0;
  }

  const hasHybridFlag =
    parsed.byokProvider !== undefined ||
    parsed.malibuModel !== undefined ||
    parsed.hybridPolicy !== undefined ||
    parsed.anthropicUrl !== undefined ||
    parsed.openaiUrl !== undefined ||
    parsed.fallbackToMalibu;

  if (!parsed.hybrid && hasHybridFlag) {
    io.stderr(`Error: hybrid options require --hybrid\n\n${PROXY_USAGE}`);
    return 2;
  }
  if (parsed.hybrid && parsed.hardwareOnly) {
    io.stderr(`Error: --hybrid cannot be combined with --hardware-only\n\n${PROXY_USAGE}`);
    return 2;
  }

  const env = io.env ?? {};
  const apiKey =
    env.MALIBU_API_KEY && env.MALIBU_API_KEY.trim() !== ""
      ? env.MALIBU_API_KEY.trim()
      : readMalibuApiKeyFile(env, (line) => io.stderr(`${line}\n`));
  const envBase = env.MALIBU_BASE_URL && env.MALIBU_BASE_URL.trim() !== "" ? env.MALIBU_BASE_URL.trim() : undefined;
  const upstream = parsed.url ?? envBase ?? DEFAULT_MALIBU_ORIGIN;

  if (parsed.hybrid) {
    const saved = readHybridConfig(env);
    const port = parsed.port ?? saved?.port ?? DEFAULT_HYBRID_PROXY_PORT;
    const anthropicUrl = parsed.anthropicUrl ?? DEFAULT_ANTHROPIC_ORIGIN;
    const openaiUrl = parsed.openaiUrl ?? DEFAULT_OPENAI_ORIGIN;
    try {
      parseAndValidateOrigin(upstream);
      parseAndValidateOrigin(anthropicUrl);
      parseAndValidateOrigin(openaiUrl);
    } catch (err) {
      io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n`);
      return 2;
    }

    const anthropicApiKey =
      env.ANTHROPIC_API_KEY && env.ANTHROPIC_API_KEY.trim() !== "" ? env.ANTHROPIC_API_KEY.trim() : undefined;
    const openaiApiKey =
      env.OPENAI_API_KEY && env.OPENAI_API_KEY.trim() !== "" ? env.OPENAI_API_KEY.trim() : undefined;
    const malibuModel = parsed.malibuModel ?? saved?.malibuModel ?? DEFAULT_HYBRID_MALIBU_MODEL;
    const policy: HybridPolicy = parsed.hybridPolicy ?? saved?.policy ?? "balanced";
    const byokProvider: HybridByokProviderMode = parsed.byokProvider ?? "auto";

    let proxy: HybridProxy;
    try {
      proxy = await startHybridProxy({
        host: parsed.host,
        port,
        malibuBaseURL: upstream,
        malibuApiKey: apiKey,
        byokProvider,
        anthropicBaseURL: anthropicUrl,
        anthropicApiKey,
        openaiBaseURL: openaiUrl,
        openaiApiKey,
        malibuModel,
        policy,
        fallbackToMalibu: parsed.fallbackToMalibu,
        fetch: io.fetch,
        log: parsed.quiet ? undefined : (line) => io.stderr(`${new Date().toISOString()} ${line}\n`),
      });
    } catch (err) {
      io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n`);
      return 1;
    }

    io.stdout(
      [
        `Malibu hybrid split-routing proxy listening on ${proxy.url}`,
        `  policy:       ${policy}`,
        `  malibu model: ${malibuModel} (${upstream}, key: ${apiKey ? "configured" : "not set"})`,
        `  byok mode:    ${byokProvider}`,
        `  anthropic:    ${anthropicUrl} (key: ${anthropicApiKey ? "configured" : "not set"})`,
        `  openai:       ${openaiUrl} (key: ${openaiApiKey ? "configured" : "not set"})`,
        `  fallback:     ${parsed.fallbackToMalibu ? "malibu on missing BYOK key" : "fail closed (401)"}`,
        `  Anthropic:    ${proxy.url}/v1/messages`,
        `  OpenAI Resp:  ${proxy.url}/v1/responses`,
        `  OpenAI Chat:  ${proxy.url}/v1/chat/completions`,
        `  Stats:        ${proxy.url}/_malibu/hybrid/stats`,
        "",
      ].join("\n"),
    );

    await (io.untilShutdown ?? defaultUntilShutdown)(proxy);
    await proxy.close();
    return 0;
  }

  const policy: AttestationPolicy = parsed.hardwareOnly ? {} : MALIBU_TEE_APP_IDENTITY;
  const port = parsed.port ?? DEFAULT_PROXY_PORT;

  let proxy: MalibuProxy;
  try {
    proxy = await startMalibuProxy({
      host: parsed.host,
      port,
      baseURL: upstream,
      apiKey,
      attestationPolicy: policy,
      discoveryTimeoutMs: parsed.timeoutMs,
      fetch: io.fetch,
      log: parsed.quiet ? undefined : (line) => io.stderr(`${new Date().toISOString()} ${line}\n`),
    });
  } catch (err) {
    io.stderr(`Error: ${err instanceof Error ? err.message : String(err)}\n`);
    return 1;
  }

  try {
    const state = await proxy.verifyModel();
    const att = state.attestation;
    io.stdout(
      [
        `Malibu EHBP proxy listening on ${proxy.url}`,
        `  upstream:     ${upstream}`,
        `  attestation:  ${parsed.hardwareOnly ? "TDX quote + key binding (hardware only)" : "app identity pinned (image + app-id + KMS)"}`,
        ...(att?.appId ? [`  app-id:       ${att.appId}`] : []),
        `  api key:      ${apiKey ? "configured" : "not configured: clients must send a Malibu key (mp_...)"}`,
        `  OpenAI base:  ${proxy.url}/v1`,
        `  Anthropic:    ${proxy.url}`,
        "",
      ].join("\n"),
    );
  } catch (err) {
    io.stderr(
      `Error: the default TEE route did not verify, so the proxy will not start: ${err instanceof Error ? err.message : String(err)}\n`,
    );
    await proxy.close();
    return 1;
  }

  await (io.untilShutdown ?? defaultUntilShutdown)(proxy);
  await proxy.close();
  return 0;
}
