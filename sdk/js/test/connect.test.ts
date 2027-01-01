import assert from "node:assert/strict";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { describe, it } from "node:test";

import {
  CLAUDE_CODE_MODEL_SLOTS,
  DEFAULT_TEE_MODEL,
  HYBRID_PLACEHOLDER_TOKEN,
  HYBRID_PROXY_ORIGIN,
  hybridConfigPath,
  runMalibuConnectCli,
  runMalibuDisconnectCli,
  setHermesModel,
  TEE_PLACEHOLDER_TOKEN,
} from "../src/connect.js";

const KEY = "mp_connect_test_key_0123456789";
const isPosix = process.platform !== "win32";

function setup(): { home: string; env: Record<string, string | undefined> } {
  const home = mkdtempSync(join(tmpdir(), "malibu-connect-"));
  const dir = join(home, ".config", "malibu");
  mkdirSync(dir, { recursive: true, mode: 0o700 });
  writeFileSync(join(dir, "api_key"), `${KEY}\n`, { mode: 0o600 });
  return { home, env: { HOME: home } };
}

function put(path: string, text: string, mode = 0o644): void {
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, text, { mode });
}

function capture() {
  const out: string[] = [];
  const err: string[] = [];
  return { out, err, stdout: (s: string) => out.push(s), stderr: (s: string) => err.push(s), text: () => out.join("") + err.join("") };
}

async function connect(env: Record<string, string | undefined>, args: string[]) {
  const io = capture();
  let t = 1_700_000_000_000;
  const code = await runMalibuConnectCli(args, { ...io, env, now: () => (t += 1000) });
  return { code, io };
}

async function disconnect(env: Record<string, string | undefined>, harness: string) {
  const io = capture();
  const code = await runMalibuDisconnectCli([harness], { ...io, env });
  return { code, io };
}

function backups(home: string): string[] {
  const dir = join(home, ".config", "malibu", "connect", "backups");
  return existsSync(dir) ? readdirSync(dir) : [];
}

const read = (p: string) => readFileSync(p, "utf8");
const mode = (p: string) => statSync(p).mode & 0o777;

interface Case {
  harness: string;
  files: (home: string) => string[];
  original: (home: string) => Record<string, string>;
  check: (home: string) => void;
}

const CASES: Case[] = [
  {
    harness: "claude-code",
    files: (h) => [join(h, ".claude", "settings.json")],
    original: (h) => ({
      [join(h, ".claude", "settings.json")]:
        '{\n    "theme": "dark",\n    "env": { "FOO": "bar", "ANTHROPIC_MODEL": "claude-opus-5", "ANTHROPIC_API_KEY": "sk-ant-x" },\n    "permissions": { "allow": ["Bash(ls)"] }\n}\n',
    }),
    check: (h) => {
      const s = JSON.parse(read(join(h, ".claude", "settings.json")));
      assert.equal(s.theme, "dark");
      assert.deepEqual(s.permissions, { allow: ["Bash(ls)"] });
      assert.equal(s.env.FOO, "bar");
      assert.equal(s.env.ANTHROPIC_BASE_URL, "https://api.malibu.tech");
      assert.equal(s.env.ANTHROPIC_AUTH_TOKEN, KEY);
      assert.equal(s.env.ANTHROPIC_MODEL, "claude-opus-5", "slots stay untouched without --model");
      assert.equal(s.env.ANTHROPIC_API_KEY, undefined, "a second credential is removed");
      if (isPosix) assert.equal(mode(join(h, ".claude", "settings.json")), 0o600, "holds the key: 0600");
    },
  },
  {
    harness: "codex",
    files: (h) => [join(h, ".codex", "config.toml")],
    original: (h) => ({
      [join(h, ".codex", "config.toml")]:
        '# my codex config\nmodel = "gpt-6"\nmodel_reasoning_effort = "high"\n\n[model_providers.other]\nname = "Other"\nbase_url = "https://other.test/v1"\n\n[mcp_servers.x]\ncommand = "x"\n',
    }),
    check: (h) => {
      const t = read(join(h, ".codex", "config.toml"));
      assert.match(t, /^# >>> malibu connect/);
      assert.match(t, /\nmodel_provider = "malibu"\nmodel = "auto"\n/);
      assert.ok(!t.includes('model = "gpt-6"'), "duplicate top-level model removed");
      assert.match(t, /model_reasoning_effort = "high"/);
      assert.match(t, /\[model_providers\.other\]/);
      assert.match(t, /\[mcp_servers\.x\]\ncommand = "x"/);
      assert.match(t, /\[model_providers\.malibu\]\nname = "Malibu"\nbase_url = "https:\/\/api\.malibu\.tech\/v1"\nenv_key = "MALIBU_API_KEY"/);
      assert.match(t, /wire_api = "responses"/);
      assert.ok(!t.includes(KEY), "codex config never holds the key");
      // Top-level keys come before the first table.
      assert.ok(t.indexOf('model_provider = "malibu"') < t.indexOf("["));
    },
  },
  {
    harness: "opencode",
    files: (h) => [join(h, ".config", "opencode", "opencode.json")],
    original: (h) => ({
      [join(h, ".config", "opencode", "opencode.json")]:
        '{"$schema":"https://opencode.ai/config.json","theme":"tokyonight","provider":{"ollama":{"npm":"x"}},"model":"ollama/llama"}',
    }),
    check: (h) => {
      const c = JSON.parse(read(join(h, ".config", "opencode", "opencode.json")));
      assert.equal(c.theme, "tokyonight");
      assert.deepEqual(c.provider.ollama, { npm: "x" });
      assert.equal(c.provider.malibu.npm, "@ai-sdk/openai-compatible");
      assert.equal(c.provider.malibu.options.baseURL, "https://api.malibu.tech/v1");
      assert.equal(c.provider.malibu.options.apiKey, `{file:${join(h, ".config", "malibu", "api_key")}}`);
      assert.deepEqual(c.provider.malibu.models.auto, { name: "auto" });
      assert.equal(c.model, "malibu/auto");
    },
  },
  {
    harness: "hermes",
    files: (h) => [join(h, ".hermes", ".env"), join(h, ".hermes", "config.yaml")],
    original: (h) => ({
      [join(h, ".hermes", ".env")]: "# Hermes env\nOPENROUTER_API_KEY=or-xyz\n",
      [join(h, ".hermes", "config.yaml")]: "model:\n  default: gpt-5.6-luna\n  provider: openai-codex\n  base_url: ''\nagent:\n  max_turns: 500\n",
    }),
    check: (h) => {
      const e = read(join(h, ".hermes", ".env"));
      assert.match(e, /^# Hermes env\nOPENROUTER_API_KEY=or-xyz\n/);
      assert.match(e, new RegExp(`\\nMALIBU_API_KEY=${KEY}\\nMALIBU_BASE_URL=https://api.malibu.tech/v1\\n`));
      if (isPosix) assert.equal(mode(join(h, ".hermes", ".env")), 0o600);
      assert.equal(
        read(join(h, ".hermes", "config.yaml")),
        "model:\n  default: \"auto\"\n  provider: malibu\n  base_url: ''\nagent:\n  max_turns: 500\n",
      );
    },
  },
];

describe("malibu connect / disconnect round trips", () => {
  for (const c of CASES) {
    it(`${c.harness}: merges into existing config, is idempotent, and restores byte for byte`, async () => {
      const { home, env } = setup();
      const original = c.original(home);
      for (const [p, t] of Object.entries(original)) put(p, t, 0o644);

      const first = await connect(env, [c.harness]);
      assert.equal(first.code, 0, first.io.text());
      assert.ok(!first.io.text().includes(KEY), "connect never prints the key");
      c.check(home);
      const after1 = c.files(home).map(read);
      assert.equal(backups(home).length, c.files(home).length);

      const second = await connect(env, [c.harness]);
      assert.equal(second.code, 0, second.io.text());
      assert.deepEqual(c.files(home).map(read), after1, "second run changes nothing");
      assert.equal(backups(home).length, c.files(home).length, "second run keeps the original backup");

      const d = await disconnect(env, c.harness);
      assert.equal(d.code, 0, d.io.text());
      for (const [p, t] of Object.entries(original)) {
        assert.equal(read(p), t, `${p} restored byte for byte`);
        if (isPosix) assert.equal(mode(p), 0o644, `${p} mode restored`);
      }
      assert.equal(backups(home).length, 0, "backups cleaned up after restore");
      assert.equal(existsSync(join(home, ".config", "malibu", "connect", `${c.harness}.json`)), false);

      const again = await disconnect(env, c.harness);
      assert.equal(again.code, 0);
      assert.match(again.io.text(), /not connected/);
    });

    it(`${c.harness}: creates missing config and disconnect removes it`, async () => {
      const { home, env } = setup();
      const r = await connect(env, [c.harness]);
      assert.equal(r.code, 0, r.io.text());
      for (const p of c.files(home)) {
        assert.ok(existsSync(p));
        if (isPosix) assert.equal(mode(p), 0o600);
      }
      const d = await disconnect(env, c.harness);
      assert.equal(d.code, 0, d.io.text());
      for (const p of c.files(home)) assert.equal(existsSync(p), false, `${p} removed`);
    });
  }
});

describe("malibu connect options", () => {
  it("claude-code --model sets every slot; a later run without --model starts from the original", async () => {
    const { home, env } = setup();
    const path = join(home, ".claude", "settings.json");
    put(path, '{"env":{"ANTHROPIC_MODEL":"claude-opus-5"}}\n');
    assert.equal((await connect(env, ["claude-code", "--model", "deepseek-v4.1-flash-1214"])).code, 0);
    let s = JSON.parse(read(path));
    for (const slot of CLAUDE_CODE_MODEL_SLOTS) assert.equal(s.env[slot], "deepseek-v4.1-flash-1214");
    assert.equal((await connect(env, ["claude"])).code, 0);
    s = JSON.parse(read(path));
    assert.equal(s.env.ANTHROPIC_MODEL, "claude-opus-5");
    assert.equal(s.env.ANTHROPIC_DEFAULT_OPUS_MODEL, undefined);
  });

  it("--tee points at the local proxy with a -tee model and refuses other models", async () => {
    const { home, env } = setup();
    const r = await connect(env, ["claude-code", "--tee"]);
    assert.equal(r.code, 0, r.io.text());
    assert.match(r.io.text(), /malibu proxy/);
    const s = JSON.parse(read(join(home, ".claude", "settings.json")));
    assert.equal(s.env.ANTHROPIC_BASE_URL, "http://127.0.0.1:8473");
    assert.equal(s.env.ANTHROPIC_AUTH_TOKEN, TEE_PLACEHOLDER_TOKEN);
    for (const slot of CLAUDE_CODE_MODEL_SLOTS) assert.equal(s.env[slot], DEFAULT_TEE_MODEL);

    const o = await connect(env, ["opencode", "--tee", "--model", "glm-5.3-flash-uncensored-tee"]);
    assert.equal(o.code, 0, o.io.text());
    const oc = JSON.parse(read(join(home, ".config", "opencode", "opencode.json")));
    assert.equal(oc.provider.malibu.options.baseURL, "http://127.0.0.1:8473/v1");
    assert.equal(oc.model, "malibu/glm-5.3-flash-uncensored-tee");

    const h = await connect(env, ["hermes", "--tee"]);
    assert.equal(h.code, 0, h.io.text());
    assert.match(read(join(home, ".hermes", ".env")), /MALIBU_BASE_URL=http:\/\/127\.0\.0\.1:8473\/v1/);

    for (const args of [["claude-code", "--tee", "--model", "auto"], ["opencode", "--tee", "--model", "deepseek-v4.1-flash"], ["codex", "--tee"], ["cursor", "--tee"]]) {
      const bad = await connect(env, args);
      assert.equal(bad.code, 2, args.join(" "));
    }
  });

  it("--dry-run writes nothing", async () => {
    const { home, env } = setup();
    const r = await connect(env, ["codex", "--dry-run", "--model", "deepseek-v4.1-flash-1214"]);
    assert.equal(r.code, 0, r.io.text());
    assert.match(r.io.text(), /new file/);
    assert.equal(existsSync(join(home, ".codex", "config.toml")), false);
    assert.equal(existsSync(join(home, ".config", "malibu", "connect")), false);
  });

  it("cursor prints manual steps and changes no files; disconnect is a no-op", async () => {
    const { home, env } = setup();
    const r = await connect(env, ["cursor", "--model", "deepseek-v4.1-flash-1214"]);
    assert.equal(r.code, 0);
    assert.match(r.io.text(), /Override OpenAI Base URL/);
    assert.match(r.io.text(), /https:\/\/api\.malibu\.tech\/v1/);
    assert.match(r.io.text(), /deepseek-v4\.1-flash-1214/);
    assert.ok(!r.io.text().includes(KEY));
    assert.equal(existsSync(join(home, ".config", "malibu", "connect")), false);
    assert.match((await connect(env, ["cursor"])).io.text(), /custom model: malibu\/auto/);
    const d = await disconnect(env, "cursor");
    assert.equal(d.code, 0);
    assert.match(d.io.text(), /Nothing to undo/);
  });

  it("refuses without a key, with an unknown harness, or over invalid JSON", async () => {
    const home = mkdtempSync(join(tmpdir(), "malibu-connect-nokey-"));
    const r = await connect({ HOME: home }, ["opencode"]);
    assert.equal(r.code, 1);
    assert.match(r.io.text(), /malibu login/);
    assert.equal((await connect({ HOME: home, MALIBU_API_KEY: KEY }, ["vim"])).code, 2);
    const injected = await connect({ HOME: home, MALIBU_API_KEY: "mp_abc\nEVIL=1" }, ["hermes"]);
    assert.equal(injected.code, 1, "a key with a newline is refused");
    assert.equal(existsSync(join(home, ".hermes", ".env")), false);

    const { home: h2, env } = setup();
    put(join(h2, ".claude", "settings.json"), "{ // comment\n}");
    const bad = await connect(env, ["claude-code"]);
    assert.equal(bad.code, 1);
    assert.match(bad.io.text(), /not plain JSON/);
    assert.equal(read(join(h2, ".claude", "settings.json")), "{ // comment\n}");
  });

  for (const [harness, file, body] of [
    ["claude-code", ".claude/settings.json", '{ "theme": "dark" }\n'],
    ["opencode", ".config/opencode/opencode.json", '{ "theme": "dark" }\n'],
    ["codex", ".codex/config.toml", 'approval_policy = "never"\n'],
    ["hermes", ".hermes/config.yaml", "model:\n  provider: other\n"],
  ] as const) {
    it(`${harness}: a config with a UTF-8 byte order mark gives the same result as one without, and is restored`, async () => {
      const results: string[] = [];
      for (const original of [body, `\uFEFF${body}`]) {
        const { home, env } = setup();
        const path = join(home, file);
        put(path, original);
        for (let run = 0; run < 2; run += 1) {
          const { code, io } = await connect(env, [harness]);
          assert.equal(code, 0, io.text());
          results.push(read(path).replaceAll(JSON.stringify(home).slice(1, -1), "<home>").replaceAll(home, "<home>"));
        }
        assert.equal((await disconnect(env, harness)).code, 0);
        assert.equal(read(path), original);
      }
      assert.equal(new Set(results).size, 1);
    });
  }

  it("refuses to clobber a hand-written [model_providers.malibu] in codex", async () => {
    const { home, env } = setup();
    const t = '[model_providers.malibu]\nname = "mine"\n';
    put(join(home, ".codex", "config.toml"), t);
    const r = await connect(env, ["codex"]);
    assert.equal(r.code, 1);
    assert.equal(read(join(home, ".codex", "config.toml")), t);
  });

  it("disconnect keeps edits made after connect in a side copy", async () => {
    const { home, env } = setup();
    const path = join(home, ".config", "opencode", "opencode.json");
    put(path, '{"theme":"a"}');
    assert.equal((await connect(env, ["opencode"])).code, 0);
    writeFileSync(path, '{"theme":"b"}');
    const d = await disconnect(env, "opencode");
    assert.equal(d.code, 0);
    assert.match(d.io.text(), /changed after connect/);
    assert.equal(read(path), '{"theme":"a"}');
    const side = backups(home).filter((f) => f.endsWith(".before-disconnect"));
    assert.equal(side.length, 1);
    assert.equal(read(join(home, ".config", "malibu", "connect", "backups", side[0]!)), '{"theme":"b"}');
  });

  it("a retried disconnect does not keep already-restored files aside", async () => {
    const { home, env } = setup();
    const envPath = join(home, ".hermes", ".env");
    const cfgPath = join(home, ".hermes", "config.yaml");
    put(envPath, "A=1\n");
    put(cfgPath, "agent: {}\n");
    assert.equal((await connect(env, ["hermes"])).code, 0);
    // Simulate a disconnect that restored .env and then stopped.
    writeFileSync(envPath, "A=1\n");
    const d = await disconnect(env, "hermes");
    assert.equal(d.code, 0, d.io.text());
    assert.doesNotMatch(d.io.text(), /changed after connect/);
    assert.equal(read(envPath), "A=1\n");
    assert.equal(read(cfgPath), "agent: {}\n");
    assert.equal(backups(home).length, 0);
  });

  it("a file connect created and the user then rewrote is kept aside before disconnect removes it", async () => {
    const { home, env } = setup();
    const path = join(home, ".config", "opencode", "opencode.json");
    assert.equal((await connect(env, ["opencode"])).code, 0);
    writeFileSync(path, '{"mine":true}');
    const d = await disconnect(env, "opencode");
    assert.equal(d.code, 0);
    assert.equal(existsSync(path), false);
    const side = backups(home).filter((f) => f.endsWith(".before-disconnect"));
    assert.equal(side.length, 1);
    assert.equal(read(join(home, ".config", "malibu", "connect", "backups", side[0]!)), '{"mine":true}');
  });

  it("a write that fails after the state is saved leaves a state that matches the files", async () => {
    const { home, env } = setup();
    const envPath = join(home, ".hermes", ".env");
    put(envPath, "A=1\n");
    // config.yaml's parent is a file, so its write fails after .env is written.
    put(join(home, ".hermes", "config.yaml"), "agent: {}\n");
    const blocked = { ...env, HERMES_HOME: join(home, ".hermes") };
    const cfg = join(home, ".hermes", "config.yaml");
    // Make the config path a directory so the atomic rename fails.
    const { rmSync } = await import("node:fs");
    rmSync(cfg);
    mkdirSync(join(cfg, "x"), { recursive: true });
    const r = await connect(blocked, ["hermes"]);
    assert.equal(r.code, 1);
    const st = JSON.parse(read(join(home, ".config", "malibu", "connect", "hermes.json")));
    const envEntry = st.files.find((f: { path: string }) => f.path === envPath);
    assert.ok(envEntry.writtenSha256 !== "", ".env was written and recorded");
    rmSync(cfg, { recursive: true });
    const d = await disconnect(blocked, "hermes");
    assert.equal(d.code, 0, d.io.text());
    assert.doesNotMatch(d.io.text(), /changed after connect/);
    assert.equal(read(envPath), "A=1\n");
  });

  it("writes through a symlinked config and keeps the link on disconnect", async () => {
    if (!isPosix) return;
    const { home, env } = setup();
    const { symlinkSync, lstatSync } = await import("node:fs");
    const real = join(home, "dotfiles", "opencode.json");
    put(real, '{"theme":"a"}');
    const link = join(home, ".config", "opencode", "opencode.json");
    mkdirSync(dirname(link), { recursive: true });
    symlinkSync(real, link);
    assert.equal((await connect(env, ["opencode"])).code, 0);
    assert.ok(lstatSync(link).isSymbolicLink());
    // A secret-bearing symlinked config gets a warning.
    const cc = join(home, ".claude", "settings.json");
    const ccReal = join(home, "dotfiles", "settings.json");
    put(ccReal, "{}");
    mkdirSync(dirname(cc), { recursive: true });
    symlinkSync(ccReal, cc);
    const r = await connect(env, ["claude-code"]);
    assert.match(r.io.text(), /is a symlink/);
    assert.ok(lstatSync(cc).isSymbolicLink());
    assert.equal(JSON.parse(read(real)).model, "malibu/auto");
    assert.equal((await disconnect(env, "opencode")).code, 0);
    assert.ok(lstatSync(link).isSymbolicLink());
    assert.equal(read(real), '{"theme":"a"}');
  });

  it("refuses a state file that names paths outside the harness config", async () => {
    const { home, env } = setup();
    assert.equal((await connect(env, ["opencode"])).code, 0);
    const victim = join(home, "important.txt");
    put(victim, "keep me");
    const sp = join(home, ".config", "malibu", "connect", "opencode.json");
    const st = JSON.parse(read(sp));
    st.files.push({ path: victim, existed: false, writtenSha256: "" });
    writeFileSync(sp, JSON.stringify(st));
    const d = await disconnect(env, "opencode");
    assert.equal(d.code, 1);
    assert.match(d.io.text(), /not a valid connect state/);
    assert.equal(read(victim), "keep me");
  });

  it("uses one key everywhere when MALIBU_API_KEY differs from the saved file", async () => {
    const { home, env } = setup();
    const r = await connect({ ...env, MALIBU_API_KEY: "mp_other_env_key_987654" }, ["opencode"]);
    assert.equal(r.code, 0);
    assert.match(r.io.text(), /differs from the key saved/);
    const c = JSON.parse(read(join(home, ".config", "opencode", "opencode.json")));
    assert.equal(c.provider.malibu.options.apiKey, "{env:MALIBU_API_KEY}");
  });

  it("honours CLAUDE_CONFIG_DIR, CODEX_HOME and HERMES_HOME", async () => {
    const { home, env } = setup();
    const e = { ...env, CLAUDE_CONFIG_DIR: join(home, "cc"), CODEX_HOME: join(home, "cx"), HERMES_HOME: join(home, "hm") };
    for (const h of ["claude-code", "codex", "hermes"]) assert.equal((await connect(e, [h])).code, 0);
    assert.ok(existsSync(join(home, "cc", "settings.json")));
    assert.ok(existsSync(join(home, "cx", "config.toml")));
    assert.ok(existsSync(join(home, "hm", "config.yaml")));
    assert.equal(existsSync(join(home, ".claude")), false);
  });
});

describe("setHermesModel", () => {
  it("handles missing, inline and block model keys", () => {
    assert.equal(setHermesModel("", "auto"), 'model:\n  provider: malibu\n  default: "auto"\n');
    assert.equal(setHermesModel("agent:\n  x: 1\n", "m"), 'agent:\n  x: 1\nmodel:\n  provider: malibu\n  default: "m"\n');
    assert.equal(setHermesModel('model: "old"\nagent: {}\n', "m"), 'model:\n  provider: malibu\n  default: "m"\nagent: {}\n');
    assert.equal(
      setHermesModel("model:\n    base_url: ''\n\nother: 1\n", "m"),
      "model:\n    provider: malibu\n    default: \"m\"\n    base_url: ''\n\nother: 1\n",
    );
  });
});

describe("connect --hybrid", () => {
  it("configures claude-code --hybrid, writes 0600 hybrid.json without keys, and restores byte-for-byte", async () => {
    const { home, env } = setup();
    const settingsPath = join(home, ".claude", "settings.json");
    const original = '{\n  "theme": "light",\n  "env": { "ANTHROPIC_MODEL": "claude-opus-4-5" }\n}\n';
    put(settingsPath, original);

    const dry = await connect(env, ["claude-code", "--hybrid", "--hybrid-policy", "aggressive", "--dry-run"]);
    assert.equal(dry.code, 0);
    assert.equal(read(settingsPath), original);
    assert.equal(existsSync(hybridConfigPath(env)), false);

    const r = await connect(env, ["claude-code", "--hybrid", "--hybrid-policy", "aggressive"]);
    assert.equal(r.code, 0);
    const updated = JSON.parse(read(settingsPath));
    assert.equal(updated.env.ANTHROPIC_BASE_URL, HYBRID_PROXY_ORIGIN);
    assert.equal(updated.env.ANTHROPIC_AUTH_TOKEN, HYBRID_PLACEHOLDER_TOKEN);
    assert.equal(updated.env.ANTHROPIC_MODEL, "claude-opus-4-5", "model slots remain untouched");
    assert.ok(!read(settingsPath).includes(KEY));

    const cfgPath = hybridConfigPath(env);
    assert.equal(existsSync(cfgPath), true);
    if (isPosix) assert.equal(mode(cfgPath), 0o600);
    const cfg = JSON.parse(read(cfgPath));
    assert.equal(cfg.policy, "aggressive");
    assert.equal(cfg.port, 8474);
    assert.ok(!read(cfgPath).includes(KEY));

    const d = await disconnect(env, "claude-code");
    assert.equal(d.code, 0);
    assert.equal(read(settingsPath), original);
    assert.equal(existsSync(cfgPath), false, "disconnect removes hybrid.json for this harness");
  });

  it("configures codex --hybrid with local Responses API URL and restores byte-for-byte", async () => {
    const { home, env } = setup();
    const codexPath = join(home, ".codex", "config.toml");
    const original = '# existing\nmodel = "gpt-5"\n';
    put(codexPath, original);

    const codexDefault = await connect(env, ["codex", "--hybrid"]);
    assert.equal(codexDefault.code, 0);
    assert.match(read(codexPath), /model = "gpt-4\.1"/, "codex --hybrid defaults to closed model so router classifies turns");
    const r = await connect(env, ["codex", "--hybrid", "--hybrid-policy", "conservative", "--model", "gpt-5"]);
    assert.equal(r.code, 0);
    const t = read(codexPath);
    assert.match(t, new RegExp(`base_url = "${HYBRID_PROXY_ORIGIN}/v1"`));
    assert.match(t, /wire_api = "responses"/);
    assert.match(t, /env_key = "MALIBU_API_KEY"/);

    const cfg = JSON.parse(read(hybridConfigPath(env)));
    assert.equal(cfg.policy, "conservative");
    assert.equal(cfg.harness, "codex");
    assert.equal(cfg.malibuModel, "auto", "closed harness --model must not become malibuModel");

    const d = await disconnect(env, "codex");
    assert.equal(d.code, 0);
    assert.equal(read(codexPath), original);
  });

  it("refuses --hybrid with --tee and refuses unsupported harnesses", async () => {
    const { env } = setup();
    const combo = await connect(env, ["claude-code", "--hybrid", "--tee"]);
    assert.equal(combo.code, 2);
    assert.match(combo.io.text(), /cannot be combined/);

    for (const h of ["cursor", "opencode", "hermes"]) {
      const bad = await connect(env, [h, "--hybrid"]);
      assert.equal(bad.code, 2, h);
      assert.match(bad.io.text(), /only for claude-code and codex/);
    }
  });
});
