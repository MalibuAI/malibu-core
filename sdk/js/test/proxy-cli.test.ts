import assert from "node:assert/strict";
import { chmodSync, mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, it } from "node:test";

import { readMalibuApiKeyFile } from "../src/proxy.js";
import { runMalibuProxyCli } from "../src/proxy-cli.js";

function configDir(key: string, mode: number): string {
  const dir = mkdtempSync(join(tmpdir(), "malibu-proxy-cli-"));
  mkdirSync(join(dir, "malibu"));
  const file = join(dir, "malibu", "api_key");
  writeFileSync(file, `${key}\n`);
  chmodSync(file, mode);
  return dir;
}

describe("malibu proxy CLI", () => {
  it("reads the key file under XDG_CONFIG_HOME and warns when others can read it", () => {
    const warnings: string[] = [];
    assert.equal(readMalibuApiKeyFile({ XDG_CONFIG_HOME: configDir("mp_from_file_123", 0o600) }, (l) => warnings.push(l)), "mp_from_file_123");
    assert.equal(warnings.length, 0);
    readMalibuApiKeyFile({ XDG_CONFIG_HOME: configDir("mp_from_file_123", 0o644) }, (l) => warnings.push(l));
    assert.equal(warnings.length, 1);
    assert.match(warnings[0]!, /chmod 600/);
  });

  it("refuses to start when the default TEE route does not verify, and never prints the key", async () => {
    const out: string[] = [];
    const err: string[] = [];
    const requested: string[] = [];
    const code = await runMalibuProxyCli(["--port", "18491"], {
      stdout: (t) => out.push(t),
      stderr: (t) => err.push(t),
      env: { MALIBU_API_KEY: "mp_env_key_secret_1", MALIBU_BASE_URL: "", XDG_CONFIG_HOME: configDir("mp_file_key_secret", 0o600) },
      fetch: async (input) => {
        requested.push(String(input instanceof Request ? input.url : input));
        return new Response("not found", { status: 404 });
      },
      untilShutdown: async () => assert.fail("must not reach shutdown"),
    });
    assert.equal(code, 1);
    assert.match(err.join(""), /did not verify/);
    assert.ok(requested.every((u) => u.startsWith("https://api.malibu.tech/")), "empty MALIBU_BASE_URL means the default origin");
    assert.ok(![...out, ...err].join("").includes("secret"));
  });

  it("rejects bad arguments with usage", async () => {
    const err: string[] = [];
    assert.equal(await runMalibuProxyCli(["--port", "nope"], { stdout: () => undefined, stderr: (t) => err.push(t) }), 2);
    assert.match(err.join(""), /Usage:/);
  });

  it("refuses --hybrid combined with --hardware-only and hybrid flags without --hybrid", async () => {
    const err1: string[] = [];
    assert.equal(
      await runMalibuProxyCli(["--hybrid", "--hardware-only"], { stdout: () => undefined, stderr: (t) => err1.push(t) }),
      2,
    );
    assert.match(err1.join(""), /cannot be combined/);

    const err2: string[] = [];
    assert.equal(
      await runMalibuProxyCli(["--hybrid-policy", "aggressive"], { stdout: () => undefined, stderr: (t) => err2.push(t) }),
      2,
    );
    assert.match(err2.join(""), /require --hybrid/);
  });

  it("starts in --hybrid mode and never prints API keys", async () => {
    const out: string[] = [];
    const err: string[] = [];
    const code = await runMalibuProxyCli(
      ["--hybrid", "--port", "18492", "--hybrid-policy", "aggressive", "--malibu-model", "deepseek-v4.1-flash", "--quiet"],
      {
        stdout: (t) => out.push(t),
        stderr: (t) => err.push(t),
        env: {
          MALIBU_API_KEY: "mp_hybrid_cli_secret_1",
          ANTHROPIC_API_KEY: "sk-ant-hybrid_cli_secret_2",
          OPENAI_API_KEY: "sk-openai-hybrid_cli_secret_3",
        },
        untilShutdown: async (proxy) => {
          const resp = await fetch(`${proxy.url}/healthz`);
          assert.equal(resp.status, 200);
          const health = (await resp.json()) as { mode: string; policy: string; malibuModel: string };
          assert.equal(health.mode, "hybrid");
          assert.equal(health.policy, "aggressive");
          assert.equal(health.malibuModel, "deepseek-v4.1-flash");
        },
      },
    );
    assert.equal(code, 0);
    const combined = out.join("") + err.join("");
    assert.match(combined, /Malibu hybrid split-routing proxy listening/);
    assert.ok(!combined.includes("secret"));
  });

  it("loads hybrid.json defaults and lets explicit CLI flags override them", async () => {
    const xdg = mkdtempSync(join(tmpdir(), "malibu-hybrid-cfg-"));
    mkdirSync(join(xdg, "malibu"));
    writeFileSync(
      join(xdg, "malibu", "hybrid.json"),
      JSON.stringify({ version: 1, policy: "conservative", malibuModel: "glm-5.3-flash", port: 18493 }),
    );
    const code1 = await runMalibuProxyCli(["--hybrid", "--quiet"], {
      stdout: () => undefined,
      stderr: () => undefined,
      env: { XDG_CONFIG_HOME: xdg },
      untilShutdown: async (proxy) => {
        assert.equal(proxy.port, 18493);
        const health = (await (await fetch(`${proxy.url}/healthz`)).json()) as { policy: string; malibuModel: string };
        assert.equal(health.policy, "conservative");
        assert.equal(health.malibuModel, "glm-5.3-flash");
      },
    });
    assert.equal(code1, 0);

    const code2 = await runMalibuProxyCli(
      ["--hybrid", "--port", "18494", "--hybrid-policy", "aggressive", "--malibu-model", "auto", "--quiet"],
      {
        stdout: () => undefined,
        stderr: () => undefined,
        env: { XDG_CONFIG_HOME: xdg },
        untilShutdown: async (proxy) => {
          assert.equal(proxy.port, 18494);
          const health = (await (await fetch(`${proxy.url}/healthz`)).json()) as { policy: string; malibuModel: string };
          assert.equal(health.policy, "aggressive");
          assert.equal(health.malibuModel, "auto");
        },
      },
    );
    assert.equal(code2, 0);
  });
});
