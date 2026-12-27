# ADR-005: Hybrid Local Split-Routing

- **Status:** Accepted
- **Scope:** Opt-in hybrid BYOK and Malibu routing (`sdk/js/src/hybrid-router.ts`, `sdk/js/src/hybrid-proxy.ts`, `malibu proxy --hybrid`, `malibu connect --hybrid`, `malibu usage`)

## Context

Developers who already hold commercial Anthropic or OpenAI API keys sometimes
want to keep flagship turns, extended thinking, or stateful turns on their own
provider account while routing fast slots and routine turns to Malibu open
models. There are two ways to build that split:

1. **Local proxy split-routing (`127.0.0.1` in `@malibu-ai/sdk`).** A local
   loopback process on the developer's machine classifies each request and
   sends it straight to Malibu or straight to `https://api.anthropic.com` /
   `https://api.openai.com`.
2. **Stateless server-side per-request pass-through.** The developer sends a
   BYOK key to a Malibu gateway endpoint on every request, and the gateway
   forwards it upstream without storing it.

## Decision

**Local-first split-routing on `127.0.0.1` (default port `8474`) is the
canonical path.**

In local split-routing, BYOK credentials, BYOK prompts, and BYOK responses
never touch Malibu servers. Malibu only receives turns explicitly routed to
the `malibu` lane, authenticated solely with `MALIBU_API_KEY`. The two upstream
lanes remain isolated at the HTTP header level: the proxy strips client auth
headers on every request and attaches only the selected lane's credential.

Server-side pass-through is not implemented. If Malibu ever offers it later,
it must be strictly stateless, TEE-attested, zero-persistence, and zero-logged,
and it must never accept consumer subscription OAuth tokens.

## ToS and Credential Hygiene Review

- **Commercial API keys (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`):** Permitted
  for local programmatic split-routing from the user's machine directly to
  `https://api.anthropic.com` and `https://api.openai.com`.
- **Consumer OAuth and subscription tokens (Claude Pro/Max, ChatGPT Plus/Pro):**
  Malibu never collects, stores, or proxies consumer OAuth tokens through
  Malibu servers, respecting Anthropic and OpenAI consumer terms. Native
  harness OAuth stays strictly local and outside Malibu.

## Billing, Stickiness, and Local Accounting

- **Billing separation:** `malibu` lane traffic bills the user's Malibu
  account. `byok` lane traffic bills the user's own Anthropic or OpenAI account
  directly.
- **Cache-aware conversation stickiness:** The router hashes `x-conversation-id`,
  `previous_response_id`, or the system prompt plus first user turn into an
  opaque SHA-256 key (never storing raw prompt text) inside a bounded in-memory
  LRU with a 5-minute warm cache window (`DEFAULT_HYBRID_CACHE_TTL_MS`).
  Active `byok` pins stay on `byok` to avoid breaking prompt caches. Active
  `malibu` pins stay on `malibu` unless a strong escalation signal fires
  (explicit thinking enabled, `reasoning.effort` of `high` or `xhigh`, an
  Opus/Pro flagship model, or a score above the policy hysteresis threshold).
- **Provider-bound artifacts:** Requests carrying Anthropic `thinking` blocks
  with `signature`, `redacted_thinking`, OpenAI `previous_response_id`, or
  `reasoning.encrypted_content` are pinned to `byok` so provider-side state
  stays valid.
- **Local usage ledger:** `~/.config/malibu/hybrid-usage.jsonl` (mode `0600`,
  directory `0700`, honoring `XDG_CONFIG_HOME`) records only aggregate token
  counts, model names, routing reason codes, and approximate public list-price
  USD estimates (not billing truth; actual Malibu charges come from the signed
  rate card). It never records prompts, responses, or API keys.

## Opt-In Default and ADR-004 Invariant

Hybrid split-routing is **off by default**. The existing EHBP TEE-only proxy in
`sdk/js/src/proxy.ts` (`malibu proxy` without `--hybrid`) stays completely
unchanged and unweakened per [ADR-004](ADR-004-unbypassable-guards.md):

- `malibu proxy --hybrid` runs in `sdk/js/src/hybrid-proxy.ts` and refuses
  `--hardware-only`.
- `malibu connect --hybrid` supports `claude-code` and `codex` only and refuses
  `--tee`.
- Missing BYOK credentials fail closed with HTTP `401` (`byok_credential_missing`)
  unless `--fallback-to-malibu` is explicitly passed. Requests carrying
  `provider_bound_artifacts` always refuse fallback and return `401`.
- `malibu proxy --hybrid` reads `~/.config/malibu/hybrid.json` (written by
  `malibu connect --hybrid`) as defaults for `policy`, `malibuModel`, and `port`;
  explicit CLI flags always override.
- The local proxy binds to `127.0.0.1` or `::1` only, rejects browser `Origin`
  and `Sec-Fetch-Site` headers, checks the `Host` header against DNS rebinding,
  and disables upstream redirect following (`redirect: "manual"`).
