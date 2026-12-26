# Canonical model registry

One TOML file per canonical model defines what the model is: identity,
verified limits, and verified capabilities. Everything that needs model
metadata (router snapshots, `/v1/models` consumers, malibu.tech docs, Console,
models.dev sync) is generated from these files.

> **Rollout status.** Runtime does not read these files yet. Production
> route metadata still comes from host config and signed router snapshots.
> Until snapshots are built with `-snapshot-routes` (below), the daily strict
> probe run is what catches drift between this registry and `/v1/models`.

The registry is static and git-reviewed. It never holds runtime state or
prices: health, circuit breakers, discovery, and the signed rate card stay in
the dynamic runtime layer. It also never holds routing topology or
credentials (upstream IDs, base URLs, API keys). Those stay host-side.

## Layout

```
catalog/models/<org>/<model>.toml   one file per canonical id ("<org>/<model>")
catalog/models/<owned_by>/<id>.toml for ids without an org prefix
catalog/models/rate-card-orphans.toml  rate-card rows with no registry model
catalog/dist/verified-models.json      generated public spec (do not edit)
catalog/dist/router-snapshot-metadata.json  generated router metadata (do not edit)
```

## Schema

```toml
id = "acme/widget-1"            # canonical id; must match the file path
public_id = "widget-1"          # clean buyer-facing id (#117); see Public IDs
display_name = "Widget 1"       # human name, 1..80 chars
owned_by = "acme"               # lowercase model author
created = 1790000000            # Unix seconds
aliases = ["widget-1"]          # sorted; unique across ids and aliases
context_window = 131072
max_output_tokens = 32768       # <= context_window
trust_tier = "routed"           # tee | routed | apple_silicon
uncensored = false
status = "active"               # active | deprecated

[capabilities]                  # every key is required
vision = true
tools = true
custom_tools = false            # GPT-style type="custom" tools; requires tools
reasoning = true
supported_reasoning_efforts = ["low", "medium", "high"]  # required when reasoning
reasoning_effort_map = {}       # requested effort -> supported effort
reasoning_field = "reasoning_content"                   # required when reasoning
response_format = true

[probe]                         # optional, reviewed exception
max_prompt_tokens = 96          # default ceiling is 40 for the 10-token probe
reason = "Chat template injects a fixed system preamble."

[serving]                       # optional, routed and tee only; before [verification]
quantization = "fp8"            # bf16|fp16|fp8|fp4|mxfp4|int8|int4|gguf|unknown|mixed
quantizations = []              # only with "mixed": sorted distinct values
precision_source = "declared"   # declared|published_weights; required for a concrete format

[verification]                  # optional, written after a passing live probe
verified_at = "2026-12-10T00:00:00Z"
probe_evidence = "https://github.com/MalibuAI/malibu-core/actions/runs/<run-id>"
claims_sha256 = "<64-hex-sha256>"
```

Unknown keys, missing keys, symlinks, and files outside the layout fail the
check. Efforts must follow the canonical order (`none`, `minimal`, `low`,
`medium`, `high`, `xhigh`, `max`). Aliases are ASCII `<org>/<model>` or
`<model>` and unique. String values are linted for URLs, IP addresses, local paths, and
credential-shaped values.

## Serving precision

`[serving]` states the numeric format a routed model is served at. It comes
from upstream metadata: a provider's declared quantization, or the dtypes of
weights it links. We do not measure it.

- `quantization` is the value all serving upstreams agree on, `mixed` when they
  disagree (then list them in `quantizations`), or `unknown` when no
  supplier states it.
  `quantizations` may include `unknown` when some upstreams state a format
  and others do not.
- A concrete format needs `precision_source`. In `verified-models.json`,
  `serving.precision_source` is `unknown` when the TOML omits it (that value
  appears only in the generated output).
- `[serving]` holds no upstream identifiers: no base checkpoint, supplier,
  endpoint or weights repo. Like upstream IDs and base URLs, those stay
  host-side, so a `base_checkpoint` (or any other) key is rejected.

`[serving]` is published in `verified-models.json` as `serving`. The feed's
contract is `schemas/verified-models-v1.schema.json` (`malibu.verified-models.v1`);
`BuildVerifiedModels` in `gateway/cmd/model-verify/generate.go` generates the
feed, and `TestVerifiedModelsFeedMatchesSchema` checks the committed feed against
the schema. `serving` is an optional, additive object, present only on models
whose TOML has `[serving]`:

| Field | Type | Values |
| --- | --- | --- |
| `quantization` | string, always | `bf16`, `fp16`, `fp8`, `fp4`, `mxfp4`, `int8`, `int4`, `gguf`, `unknown`, `mixed` |
| `quantizations` | string array, only with `mixed` | two or more of the values above except `mixed`, sorted; may include `unknown` |
| `precision_source` | string, always | `declared`, `published_weights`, or `unknown` (the output-only default when the TOML omits it) |

Consumers should treat any value they do not recognise as `unknown`.

The gateway also lists these three fields on each `GET /v1/models` entry whose
model has `[serving]` (SPEC-006 §5.3), and omits them otherwise. `model-verify
-write` compiles them into `gateway/internal/config/serving_precision_gen.go`,
which `make model-registry-check` drift-checks like the other generated files;
a gateway redeploy publishes a changed declaration.

`claims_sha256` deliberately does not cover `[serving]`. The live probe can't
check precision, so a `verified` status must not appear to vouch for it.
Updating a declaration also does not need a re-probe.

## Public IDs

`public_id` is the short buyer-facing name (`glm-5.3-flash`, `qwen3-coder-30b`):
lowercase, no namespace, and no quant or format suffix (`-free`, `-4bit`,
`-8bit`, `-mxfp4-q8`). Entries in `rate-card-orphans.toml` may also carry
one. It is an additional name for the model. The `id`, the `aliases`, the
rate-card row and the artifact the nodes serve do not change, and every
existing ID keeps resolving.

A public ID is matched exactly: case-insensitive, trimmed, with an optional
leading `malibu/`. Namespace and suffix normalization never apply to it, so
look-alike spellings such as `mlx-community/Kimi-K3-4bit` resolve exactly as
before. `make model-registry-generate` writes the table of public IDs that
do not already resolve into
`gateway/internal/config/public_model_ids_gen.go` and
`coordinator/internal/billing/public_model_ids_gen.go`.
`NormalizeModelKey` on both sides then routes and bills a public ID as its
catalog key. The check rejects a public ID if it duplicates another public
ID, or if it is, or already normalizes to, an existing registry id, alias,
orphan or rate-card row with a different catalog key.

Public IDs are permanent. `catalog/public-model-ids.lock.json` is
append-only: generation adds new public IDs to it, and a locked ID keeps its
catalog key after its model drops it. Assigning a locked ID to another model
fails the check. `catalog/dist/public-model-ids.json` lists every public ID
with its catalog key and registry id. `test/fixtures/model-key-golden.json`
pins how every legacy ID resolved before public IDs existed, and the gateway
and coordinator tests assert it.

Public IDs and the `malibu/` prefix are request-time spellings handled by the
Go gateway and coordinator only. The Python normalizer ports
(`scripts/tests/fixtures/normalize_model_key_cases.json`) work on catalog
keys and served artifact IDs, not on buyer request strings, and do not need
them.

Public IDs are accept-only for now: `GET /v1/models` does not list them yet.

## Commands

```bash
make model-registry-check      # offline: schema, uniqueness, aliases, rate-card parity, drift
make model-registry-generate   # rewrite catalog/dist after editing TOML
MALIBU_API_KEY=... make model-registry-probe MODELS=acme/widget-1   # live probes
```

Rate-card parity counts a model as priced when it has a row in the signed
`catalog/static/rate-card.json` or in `billing.routed_rate_card` of
`coordinator/dist/coordinator.yaml` (routed models priced outside the signed
card, SPEC-005 §5.6.1). Pass `-coordinator-config` to read another yaml.

`make model-registry-check` runs in CI on every PR. The
`model-registry-probe` workflow runs live probes for changed model files on
PRs (every active model when the verifier changes), for every active model
daily on `main`, and for any subset on manual dispatch from `main`.

## Live probes

For each selected model the verifier checks, against `GET /v1/models` and
`POST /v1/chat/completions`:

- metadata parity with the live catalog (limits, capabilities, aliases; created is advisory)
- basic chat: valid `finish_reason`, non-empty usage, and `prompt_tokens` at
  most 40 for a 10-token prompt (hidden prompt bloat)
- `vision = true`: a solid red 64x64 PNG must be identified as red (a 1x1
  image is degenerate after encoder resizing and gave false negatives);
  `vision = false`: an image must get HTTP 400 `unsupported_media`
- `tools = true`: a function tool call with valid JSON arguments
  (`tool_choice = "auto"` with an explicit instruction)
- `custom_tools = true`: with the custom tool forced via `tool_choice`, the
  response contains a `type = "custom"` call with input
- every `supported_reasoning_efforts` value returns HTTP 200
- streaming SSE: valid chunks, terminal `finish_reason`, usage with
  `stream_options.include_usage`, and `[DONE]`

- `response_format = true`: a `json_object` request returns a JSON object

`tee` models are served only over EHBP, so plain-HTTPS behavioral checks
cannot reach them. For them the verifier runs metadata parity plus one
`tee_ehbp_required` check: a plain chat request must get HTTP 400 with error
code `ehbp_required`. A 200 means the EHBP-only gate is broken and fails the
model. Because that pass says nothing about capability claims, `tee` models
are never stamped and a `[verification]` block on one fails validation.

A model passes only when every behavioral check passes. HTTP 429/502/503
after one retry marks the model `unavailable` for that run (runtime state,
not a registry defect). Metadata parity is advisory on PRs, because
production serves the old values until the merged registry is deployed, and
strict on the daily and manual runs.

Probe reports record only status codes, error codes, and assertion results,
never raw upstream messages or model output.

A failure blocks the run (non-zero exit) only when the model is currently
`verified` (a regression), when strict metadata parity finds drift, or when
a strict full run finds live models with no registry entry. Failures of
unverified models are known defects: they are reported, not blocking, so the
daily alarm stays green until something new breaks.

CI runs use `-public`, which keeps status codes, error codes, and token
counts out of public logs and artifacts. Run locally without `-public` for
detail.

## Verification status

`catalog/dist/verified-models.json` lists every registry model with
`verification.status`. It is `verified` only when the TOML has a
`[verification]` block pointing at a probe run where that model passed;
otherwise it is `unverified` (declared, not yet probe-proven). Blocks are written by the verifier, never by hand:

```bash
gh run download <run-id> -n model-probe-report
cd gateway && go run ./cmd/model-verify -root .. \
  -stamp-report ../model-probe-report.json \
  -stamp-run-url https://github.com/MalibuAI/malibu-core/actions/runs/<run-id>
go run ./cmd/model-verify -root .. -write
```

Only models that passed are stamped, and only when the report's
`claims_sha256` matches the current TOML. The block stores that hash, so any
later change to limits, capabilities, aliases, status, trust tier, or probe
overrides fails `make model-registry-check` until the model is re-probed and
re-stamped (or the block is removed).

## Router snapshots

`router-snapshot-metadata.json` carries the route fields the gateway reads
from `macprovider.router-snapshot.v1` models (limits, capabilities, effort
maps, created, aliases) for `routed` and `tee` models, with
`discovery_enrich = false` so discovery cannot overwrite verified values.

To build a full unsigned snapshot body, merge the registry with a host-side
topology file that holds only routing fields:

```bash
cd gateway && go run ./cmd/model-verify -root .. \
  -snapshot-routes routes.json -snapshot-version 42 \
  -snapshot-generated-at 2026-12-10T00:00:00Z \
  -snapshot-expires-at 2026-12-17T00:00:00Z -snapshot-out snapshot.json
```

```json
{"routes": {"acme/widget-1": {"upstream_id": "...", "upstreams": [{"base_url": "...", "zdr": true}]}}}
```

The command runs the full offline registry check first and writes the
snapshot only if it passes. The output file is mode 0600. Each route accepts
only routing fields: `upstream_id`, `base_url`, `header_timeout_s`,
`upstreams`, `allow_spillover`, `allow_remote_image_urls`,
`image_token_bound`, `ehbp_enabled`, `ehbp_upstream_url`,
`disable_anthropic_native`, `ehbp_enclave_cache` (needs `ehbp_enabled` and
`ehbp_upstream_url`) and `zdr` (a route's own `base_url` leg only; with
`upstreams`, set `zdr` on each upstream). Model metadata keys in the
topology file are rejected, as are unknown keys and inline credentials.

Every active `routed` or `tee` model needs a route. The command names each
one the topology leaves out (`note: active router-backed model ... has no
route`). A model left out of the snapshot is not anchored: if relay discovery
lists it, `/v1/models` shows discovery defaults instead of the catalog
limits, and it disappears when the relay is down. Snapshot models stay
listed during relay downtime and answer 503, not 404.

Relay discovery hides relay ids that are alias spellings of a configured
model (org-prefixed or re-punctuated ids, or a relay leg's `upstream_id`),
so each model is listed once. See `router_backend.discovery.hide_catalog_duplicates`
and `keep_catalog_duplicates` in `gateway/gateway.yaml.example`.

Sign the output with the existing snapshot key; the gateway hydrates
credentials from host config after verifying the signature.
`router-snapshot-metadata.json` is public and carries no URLs, upstream
IDs, or credentials.
