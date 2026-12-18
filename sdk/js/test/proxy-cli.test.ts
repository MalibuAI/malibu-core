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
});
