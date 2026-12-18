import { type AttestationPolicy, MALIBU_TEE_APP_IDENTITY } from "./attestation.js";
import { DEFAULT_MALIBU_ORIGIN } from "./key-manager.js";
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
  readonly untilShutdown?: (proxy: MalibuProxy) => Promise<void>;
}

export const PROXY_USAGE = `Usage:
  malibu proxy [options]

Runs a local proxy on 127.0.0.1 that seals every request with RFC 9458 EHBP to
a TEE route whose Intel TDX attestation it verifies itself, so tools that speak
plain OpenAI or Anthropic HTTP get end-to-end encryption. Requests are never
sent unsealed: models without an attested TEE route are refused.

Options:
  --port <n>               Port on 127.0.0.1 (default: ${DEFAULT_PROXY_PORT})
  --host <addr>            127.0.0.1 (default) or ::1; other addresses are refused
  --url <origin>           Malibu gateway (default: MALIBU_BASE_URL or ${DEFAULT_MALIBU_ORIGIN})
  --hardware-only          Check the TDX quote and key binding only, without
                           Malibu's app identity (image + app-id + KMS)
  --timeout-ms <ms>        Key and attestation discovery timeout (default: 10000)
  --quiet                  Do not log one line per request
  -h, --help               Show this help

API key: MALIBU_API_KEY, else $XDG_CONFIG_HOME/malibu/api_key (default
~/.config/malibu/api_key). With neither, only a Malibu key (mp_...) sent by the
client is forwarded; other credentials are refused locally.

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
  port: number;
  host: string;
  url?: string;
  hardwareOnly: boolean;
  timeoutMs?: number;
  quiet: boolean;
}

function parseProxyArgs(args: readonly string[]): ParsedProxyArgs {
  const out: ParsedProxyArgs = {
    help: false,
    port: DEFAULT_PROXY_PORT,
    host: "127.0.0.1",
    hardwareOnly: false,
    quiet: false,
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

  const env = io.env ?? {};
  const apiKey =
    env.MALIBU_API_KEY && env.MALIBU_API_KEY.trim() !== ""
      ? env.MALIBU_API_KEY.trim()
      : readMalibuApiKeyFile(env, (line) => io.stderr(`${line}\n`));
  const policy: AttestationPolicy = parsed.hardwareOnly ? {} : MALIBU_TEE_APP_IDENTITY;
  const envBase = env.MALIBU_BASE_URL && env.MALIBU_BASE_URL.trim() !== "" ? env.MALIBU_BASE_URL.trim() : undefined;
  const upstream = parsed.url ?? envBase ?? DEFAULT_MALIBU_ORIGIN;

  let proxy: MalibuProxy;
  try {
    proxy = await startMalibuProxy({
      host: parsed.host,
      port: parsed.port,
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
