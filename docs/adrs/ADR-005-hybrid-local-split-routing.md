# ADR-005: Hybrid Local Split-Routing

- **Status:** Accepted
- **Scope:** Opt-in hybrid BYOK and Malibu routing (`sdk/js/src/hybrid-router.ts`, `sdk/js/src/hybrid-proxy.ts`, `malibu proxy --hybrid`, `malibu connect --hybrid`, `malibu usage`)

## Decision

**Local-first split-routing on `127.0.0.1:8474` is the canonical path.**

BYOK credentials, prompts, and responses never touch Malibu servers. Malibu only receives `malibu`-lane turns authenticated solely with `MALIBU_API_KEY`. The proxy strips client auth headers on every request and attaches only the selected lane's credential.

Server-side per-request pass-through is not implemented. If offered later, it must be stateless, TEE-attested, zero-persistence, and zero-logged, and must reject consumer subscription OAuth tokens.

## ToS and Credential Hygiene

- **Commercial API keys (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`):** Permitted for local programmatic split-routing directly to `https://api.anthropic.com` and `https://api.openai.com`.
- **Consumer OAuth tokens (Claude Pro/Max, ChatGPT Plus/Pro):** Never collected, stored, or proxied through Malibu servers. Native harness OAuth stays local and outside Malibu.

## Billing, Stickiness, and Opt-In Invariant

- **Billing:** `malibu` lane bills Malibu; `byok` lane bills the user's provider account.
- **Stickiness:** Opaque SHA-256 conversation digest (`x-conversation-id`, `previous_response_id`, or system + first user turn) in a bounded LRU with a 5-minute TTL (`DEFAULT_HYBRID_CACHE_TTL_MS`). Active `byok` pins stay on `byok`; active `malibu` pins stay warm unless thinking, `high`/`xhigh` reasoning, flagship Opus/Pro, or score hysteresis escalates.
- **Provider-bound artifacts:** `thinking` blocks with `signature`, `redacted_thinking`, `previous_response_id`, and `reasoning.encrypted_content` stay pinned to `byok`.
- **Usage ledger:** `~/.config/malibu/hybrid-usage.jsonl` (`0600` in `0700` dir) stores only aggregate token counts, model names, reasons, and approximate list-price estimates (not billing truth).
- **Opt-in default:** `sdk/js/src/proxy.ts` (`malibu proxy` without `--hybrid`) stays unchanged per [ADR-004](ADR-004-unbypassable-guards.md). `malibu proxy --hybrid` refuses `--hardware-only`, and `malibu connect --hybrid` supports `claude-code` and `codex` only (refuses `--tee`).
- **Fail-closed defaults:** Missing BYOK credentials return `401` (`byok_credential_missing`) unless `--fallback-to-malibu` is set; `provider_bound_artifacts` always refuse fallback. `malibu proxy --hybrid` reads `~/.config/malibu/hybrid.json` as defaults with explicit flags overriding.
- **Loopback hardening:** Binds to `127.0.0.1` or `::1` only, rejects browser `Origin`/`Sec-Fetch-Site` headers, checks `Host`, and uses `redirect: "manual"`.
