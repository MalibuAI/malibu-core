import assert from "node:assert/strict";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, it } from "node:test";

import { LOGIN_CLIENT_NAME, normalizeOrigin, runMalibuLoginCli, runMalibuLogoutCli } from "../src/login.js";
import { readMalibuApiKeyFile } from "../src/proxy.js";

const KEY = "mp_test_device_key_0123456789";

function tempHome(): string {
  return mkdtempSync(join(tmpdir(), "malibu-login-"));
}

function capture() {
  const out: string[] = [];
  const err: string[] = [];
  return { out, err, stdout: (s: string) => out.push(s), stderr: (s: string) => err.push(s) };
}

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

const isPosix = process.platform !== "win32";

describe("malibu login", () => {
  it("runs the device flow, honours slow_down, and saves the key 0600 without printing it", async () => {
    const home = tempHome();
    const env = { HOME: home };
    const calls: { url: string; body: unknown; redirect?: RequestRedirect }[] = [];
    const polls = [
      jsonResponse(400, { error: "authorization_pending", interval: 5 }),
      jsonResponse(400, { error: { code: "slow_down", message: "slow down" }, interval: 5 }),
      jsonResponse(200, { access_token: KEY, api_key: KEY, token_type: "Bearer", key_id: "k1", client_name: LOGIN_CLIENT_NAME }),
    ];
    const fetchMock = (async (url: string | URL, init?: RequestInit) => {
      calls.push({ url: String(url), body: JSON.parse(String(init?.body)), redirect: init?.redirect });
      if (String(url).endsWith("/v1/auth/device/start")) {
        return jsonResponse(200, {
          device_code: "mdc_abc",
          user_code: "BCDF-GHJK",
          verification_uri: "https://malibu.tech/console/connect",
          verification_uri_complete: "https://malibu.tech/console/connect?code=BCDFGHJK",
          expires_in: 600,
          interval: 5,
        });
      }
      return polls.shift()!;
    }) as typeof fetch;
    const sleeps: number[] = [];
    let clock = 0;
    const opened: string[] = [];
    const io = capture();
    const code = await runMalibuLoginCli([], {
      ...io,
      env,
      fetch: fetchMock,
      sleep: async (ms) => {
        sleeps.push(ms);
        clock += ms;
      },
      now: () => clock,
      openUrl: (u) => {
        opened.push(u);
        return true;
      },
    });
    assert.equal(code, 0, io.err.join(""));
    assert.deepEqual(sleeps, [5000, 5000, 10000]);
    assert.equal(calls[0]!.url, "https://api.malibu.tech/v1/auth/device/start");
    assert.deepEqual(calls[0]!.body, { client_name: LOGIN_CLIENT_NAME });
    assert.deepEqual(calls[1]!.body, { device_code: "mdc_abc" });
    assert.ok(calls.every((c) => c.redirect === "error"));
    assert.deepEqual(opened, ["https://malibu.tech/console/connect?code=BCDFGHJK"]);
    const stdout = io.out.join("");
    assert.match(stdout, /BCDF-GHJK/);
    assert.ok(!stdout.includes(KEY) && !io.err.join("").includes(KEY), "key must never be printed");
    const path = join(home, ".config", "malibu", "api_key");
    assert.equal(readFileSync(path, "utf8"), `${KEY}\n`);
    if (isPosix) {
      assert.equal(statSync(path).mode & 0o777, 0o600);
      assert.equal(statSync(join(home, ".config", "malibu")).mode & 0o777, 0o700);
    }
    // malibu proxy reads the same file.
    assert.equal(readMalibuApiKeyFile({ XDG_CONFIG_HOME: join(home, ".config") }), KEY);
  });

  it("stops on access_denied and saves nothing; does not open a browser over SSH", async () => {
    const home = tempHome();
    const opened: string[] = [];
    const fetchMock = (async (url: string | URL) =>
      String(url).endsWith("/start")
        ? jsonResponse(200, { device_code: "mdc_x", user_code: "BCDF-GHJK", verification_uri: "https://malibu.tech/console/connect", expires_in: 600, interval: 5 })
        : jsonResponse(400, { error: "access_denied" })) as typeof fetch;
    const io = capture();
    const code = await runMalibuLoginCli([], {
      ...io,
      env: { HOME: home, SSH_CONNECTION: "1" },
      fetch: fetchMock,
      sleep: async () => undefined,
      openUrl: (u) => {
        opened.push(u);
        return true;
      },
    });
    assert.equal(code, 1);
    assert.match(io.err.join(""), /denied/);
    assert.equal(opened.length, 0);
    assert.equal(existsSync(join(home, ".config", "malibu", "api_key")), false);
  });

  it("gives up when the code expires", async () => {
    let clock = 0;
    const fetchMock = (async (url: string | URL) =>
      String(url).endsWith("/start")
        ? jsonResponse(200, { device_code: "mdc_x", user_code: "C", verification_uri: "https://x.test/c", expires_in: 12, interval: 5 })
        : jsonResponse(400, { error: "authorization_pending" })) as typeof fetch;
    const io = capture();
    const code = await runMalibuLoginCli(["--no-browser"], {
      ...io,
      env: { HOME: tempHome() },
      fetch: fetchMock,
      sleep: async (ms) => {
        clock += ms;
      },
      now: () => clock,
    });
    assert.equal(code, 1);
    assert.match(io.err.join(""), /expired/);
  });

  it("saves a key from --key-stdin or MALIBU_API_KEY, and keeps an existing key unless --force", async () => {
    const home = tempHome();
    const path = join(home, ".config", "malibu", "api_key");
    let io = capture();
    assert.equal(await runMalibuLoginCli(["--key-stdin"], { ...io, env: { HOME: home }, readStdin: async () => `  ${KEY}\n` }), 0);
    assert.equal(readFileSync(path, "utf8"), `${KEY}\n`);

    io = capture();
    assert.equal(await runMalibuLoginCli([], { ...io, env: { HOME: home, MALIBU_API_KEY: "mp_other_key_123456" } }), 0);
    assert.match(io.out.join(""), /Already signed in/);
    assert.equal(readFileSync(path, "utf8"), `${KEY}\n`);

    io = capture();
    assert.equal(await runMalibuLoginCli(["--force"], { ...io, env: { HOME: home, MALIBU_API_KEY: "mp_other_key_123456" } }), 0);
    assert.equal(readFileSync(path, "utf8"), "mp_other_key_123456\n");
    assert.ok(!io.out.join("").includes("mp_other_key_123456"));

    io = capture();
    assert.equal(await runMalibuLoginCli(["--key-stdin", "--force"], { ...io, env: { HOME: home }, readStdin: async () => "not a key" }), 1);
    assert.equal(readFileSync(path, "utf8"), "mp_other_key_123456\n");
  });

  it("tightens an existing config dir to 0700 and honours XDG_CONFIG_HOME", async () => {
    const xdg = tempHome();
    mkdirSync(join(xdg, "malibu"), { mode: 0o755 });
    const io = capture();
    assert.equal(await runMalibuLoginCli(["--key-stdin"], { ...io, env: { HOME: "/nonexistent", XDG_CONFIG_HOME: xdg }, readStdin: async () => KEY }), 0);
    assert.equal(readFileSync(join(xdg, "malibu", "api_key"), "utf8"), `${KEY}\n`);
    if (isPosix) assert.equal(statSync(join(xdg, "malibu")).mode & 0o777, 0o700);
  });

  it("treats an empty or malformed key file as signed out", async () => {
    const home = tempHome();
    const dir = join(home, ".config", "malibu");
    mkdirSync(dir, { recursive: true });
    writeFileSync(join(dir, "api_key"), "", { mode: 0o600 });
    const io = capture();
    assert.equal(await runMalibuLoginCli(["--key-stdin"], { ...io, env: { HOME: home }, readStdin: async () => KEY }), 0);
    assert.equal(readFileSync(join(dir, "api_key"), "utf8"), `${KEY}\n`);
  });

  it("logout names harnesses that are still connected", async () => {
    const home = tempHome();
    const dir = join(home, ".config", "malibu");
    mkdirSync(dir, { recursive: true });
    writeFileSync(join(dir, "api_key"), KEY, { mode: 0o600 });
    const io = capture();
    assert.equal(await runMalibuLogoutCli([], { ...io, env: { HOME: home }, connected: ["opencode"] }), 0);
    assert.match(io.out.join(""), /Still connected: opencode/);
  });

  it("logout deletes the key file", async () => {
    const home = tempHome();
    const dir = join(home, ".config", "malibu");
    mkdirSync(dir, { recursive: true });
    writeFileSync(join(dir, "api_key"), KEY, { mode: 0o600 });
    let io = capture();
    assert.equal(await runMalibuLogoutCli([], { ...io, env: { HOME: home } }), 0);
    assert.equal(existsSync(join(dir, "api_key")), false);
    assert.match(io.out.join(""), /revoke/);
    io = capture();
    assert.equal(await runMalibuLogoutCli([], { ...io, env: { HOME: home } }), 0);
    assert.match(io.out.join(""), /No key saved/);
  });

  it("accepts only https or loopback http gateway origins", () => {
    assert.equal(normalizeOrigin("https://api.malibu.tech/v1/"), "https://api.malibu.tech");
    assert.equal(normalizeOrigin("http://127.0.0.1:8080"), "http://127.0.0.1:8080");
    assert.equal(normalizeOrigin("http://[::1]:8080"), "http://[::1]:8080");
    assert.equal(normalizeOrigin("http://localhost:8080/v1"), "http://localhost:8080");
    assert.throws(() => normalizeOrigin("http://api.malibu.tech"), /https/);
    assert.throws(() => normalizeOrigin("https://api.malibu.tech/other"), /origin/);
  });
});
