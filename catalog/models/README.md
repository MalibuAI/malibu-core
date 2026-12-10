# Canonical model registry

One TOML file per canonical model defines what the model is: identity,
verified limits, and verified capabilities. Everything that needs model
metadata (router snapshots, `/v1/models` consumers, malibu.tech docs, Console,
models.dev sync) is generated from these files.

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

[verification]                  # optional, written after a passing live probe
verified_at = "2026-12-10T00:00:00Z"
probe_evidence = "https://github.com/MalibuAI/malibu-core/actions/runs/<run-id>"
```

Unknown keys, missing keys, symlinks, and files outside the layout fail the
check. String values are linted for URLs, IP addresses, local paths, and
credential-shaped values.

## Commands

```bash
make model-registry-check      # offline: schema, uniqueness, aliases, rate-card parity, drift
make model-registry-generate   # rewrite catalog/dist after editing TOML
MALIBU_API_KEY=... make model-registry-probe MODELS=acme/widget-1   # live probes
```

`make model-registry-check` runs in CI on every PR. The
`model-registry-probe` workflow runs live probes for changed model files on
PRs and for any subset on manual dispatch.

## Live probes

For each selected model the verifier checks, against `GET /v1/models` and
`POST /v1/chat/completions`:

- metadata parity with the live catalog (limits, capabilities, aliases, created)
- basic chat: valid `finish_reason`, non-empty usage, and `prompt_tokens` at
  most 40 for a 10-token prompt (hidden prompt bloat)
- `vision = true`: a 1x1 red PNG must be identified as red;
  `vision = false`: an image must get HTTP 400 `unsupported_media`
- `tools = true`: a function tool call with valid JSON arguments
- `custom_tools = true`: `type = "custom"` tool passthrough succeeds
- every `supported_reasoning_efforts` value returns HTTP 200
- streaming SSE: valid chunks, terminal `finish_reason`, usage with
  `stream_options.include_usage`, and `[DONE]`

Probe reports record only status codes, error codes, and assertion results,
never raw upstream messages or model output.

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
  -snapshot-generated-at 2026-12-10T00:00:00Z -snapshot-out snapshot.json
```

```json
{"routes": {"acme/widget-1": {"upstream_id": "...", "upstreams": [{"base_url": "..."}]}}}
```

Model metadata keys in the topology file are rejected, as are inline
credentials. Sign the output with the existing snapshot key; the gateway
hydrates credentials from host config after verifying the signature.
