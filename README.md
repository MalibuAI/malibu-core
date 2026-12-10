# Malibu Core

[![Gateway status](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2FMalibuAI%2Fmalibu-core%2Fstatus-badges%2Fstatus.json)](https://api.malibu.tech/healthz)
[![Gateway latency](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2FMalibuAI%2Fmalibu-core%2Fstatus-badges%2Flatency.json)](https://github.com/MalibuAI/malibu-core/actions/workflows/status-badge.yml)
[![Probe-verified models](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2FMalibuAI%2Fmalibu-core%2Fstatus-badges%2Fverified-models.json)](catalog/dist/verified-models.json)
[![Live models](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2FMalibuAI%2Fmalibu-core%2Fstatus-badges%2Fmodels-live.json)](https://api.malibu.tech/v1/models)

Core backend services, protocol crates, signed catalog, and verification harness
for the Malibu network (`MalibuAI/malibu-core`).

## Architecture

```text
Provider Node / Engine
        |
        | outbound WebSocket
        v
coordinator
  provider pool, routing, billing ledger, payouts, trust pools, stats
        |
        | internal buyer API
        v
gateway
  API keys, quotas, OpenAI-compatible /v1 surface
        |
        +--> https://api.malibu.tech/v1
        +--> https://portal.malibu.tech
```

## Repository Layout

| Path | Purpose |
|---|---|
| [`coordinator/`](coordinator/) | Go coordinator: provider pool, routing, billing ledger, payouts, auth, operator APIs |
| [`gateway/`](gateway/) | Go buyer gateway: API keys, quotas, OpenAI-compatible `/v1` surface |
| [`verify/`](verify/) | Standalone receipt verifier CLI and schemas |
| [`relayblind/`](relayblind/) | Shared Go protocol module for relay-blind encryption and App Attest verification |
| [`catalog/`](catalog/) | Signed static feeds (`static/`) and autotune catalog (`autotune/`) |
| [`golden/`](golden/) | Golden-path registry, formal state-machine specs, and drift lock |
| [`test/`](test/), [`testdata/`](testdata/) | Cross-service Go integration tests, network harness, and shared fixtures |
| [`specs/`](specs/), [`schemas/`](schemas/) | Normative SPEC corpus, `AUTHORITY.json`, `CONFORMANCE.json`, and JSON schemas |
| [`frontdoor/`](frontdoor/) | Provider portal static bundle and nginx config |
| [`ops/`](ops/), [`scripts/`](scripts/) | Malibu Station runtime updater, exception register, golden guards, and ops scripts |
| [`docs/adrs/`](docs/adrs/) | Core Architecture Decision Records (`ADR-001`..`ADR-004`) |

## Development

Run lightweight checks locally or the full Linux suite in CI:

```bash
make vet
make fmt-check
make lint-coordinator
make golden-lint
make golden-specs
make test
python3 scripts/gen_spec_index.py --check
python3 scripts/check_spec_governance.py --split-repo
```

See [`AGENTS.md`](AGENTS.md) and [`CONTRIBUTING.md`](CONTRIBUTING.md) for the
golden-path proof workflow and contributor guidelines.

## Security

Never commit API keys, private keys, payout keys, `.env` files, buyer prompts,
provider tokens, or private operator infrastructure details. Report security
issues privately as described in [`SECURITY.md`](SECURITY.md).

## License

Released under the [MIT License](LICENSE).
