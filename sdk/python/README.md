# malibu-sdk

Drop-in RFC 9458 EHBP encrypted inference transport for `https://api.malibu.tech` (Intel TDX attested). Works with the official Python `openai` and `anthropic` SDKs (both sync and async).

## Install

```bash
pip install malibu-sdk openai
# or with Anthropic SDK:
pip install malibu-sdk anthropic
```

## Quickstart: OpenAI SDK (2 lines)

```python
import os
from openai import OpenAI
from malibu_sdk import MALIBU_BASE_URL, create_httpx_client

client = OpenAI(
    base_url=MALIBU_BASE_URL,
    api_key=os.environ["MALIBU_API_KEY"],
    http_client=create_httpx_client(),
)

resp = client.chat.completions.create(
    model="deepseek-v4.1-flash-1214-uncensored-tee",
    messages=[{"role": "user", "content": "Summarize confidential computing in two sentences."}],
)
print(resp.choices[0].message.content)
```

Streaming SSE works out of the box:

```python
stream = client.chat.completions.create(
    model="glm-5.3-flash-uncensored",
    messages=[{"role": "user", "content": "Write a haiku about hardware enclaves."}],
    stream=True,
)
for chunk in stream:
    print(chunk.choices[0].delta.content or "", end="", flush=True)
```

## Quickstart: Async OpenAI SDK

```python
import os
from openai import AsyncOpenAI
from malibu_sdk import MALIBU_BASE_URL, create_async_httpx_client

client = AsyncOpenAI(
    base_url=MALIBU_BASE_URL,
    api_key=os.environ["MALIBU_API_KEY"],
    http_client=create_async_httpx_client(),
)
```

## Quickstart: Anthropic SDK (2 lines)

```python
import os
from anthropic import Anthropic
from malibu_sdk import MALIBU_ANTHROPIC_BASE_URL, create_httpx_client

client = Anthropic(
    base_url=MALIBU_ANTHROPIC_BASE_URL,
    api_key=os.environ["MALIBU_API_KEY"],
    http_client=create_httpx_client(),
)

msg = client.messages.create(
    model="deepseek-v4.1-flash-1214-uncensored-tee",
    max_tokens=256,
    messages=[{"role": "user", "content": "Hello from an encrypted channel."}],
)
print(msg.content)
```

## Intel TDX DCAP Attestation & Pinning

By default (`verify_attestation=True`), the SDK fetches `/.well-known/hpke-keys` and `/v1/ehbp/attestation`, verifies the full Intel DCAP ECDSA-P256 quote signature, Intel TD Quoting Enclave (`TD_QE`) identity, PCK certificate chain to the pinned Intel SGX Root CA, TD policy (non-debug, non-migratable, Intel-signed TDX module), and constant-time `report_data` binding to `SHA256(ohttp-keys)`.

**What the default proves, and what it does not.** With no pins, a passing check proves the key you encrypt to is held by a genuine Intel TDX machine. It does not prove that machine runs Malibu's code: `code_identity_pinned` is `false`. Intel TCB level and PCK revocation are not checked offline either (`tcb_status` is `not_evaluated`), so an out-of-date or revoked TDX platform would still pass.

To pin code identity, pin all five measurement registers and set `require_measurement_pins`. `code_identity_pinned` is `true` only when MRTD and RTMR0-3 all match, the same rule as the `malibu-verify tee` CLI. Check `valid` as well: `code_identity_pinned` reports only the five registers, so it can be `True` while another check (such as the confinement hash) fails. MRTD and RTMR0-2 measure the TDX firmware and the dstack OS image, which other CVMs on the same image share. RTMR3 measures the application and changes with every Malibu release. `MALIBU_TEE_IMAGE_PINS` holds Malibu's published MRTD and RTMR0-2 (from https://malibu.tech/verify) as an opt-in starting point. On their own they only reject machines on a different image, and a CVM image upgrade changes them.

```python
import dataclasses
from malibu_sdk import MALIBU_TEE_IMAGE_PINS, create_httpx_client

http_client = create_httpx_client(
    attestation_policy=dataclasses.replace(
        MALIBU_TEE_IMAGE_PINS,                # MRTD + RTMR0-2: the published CVM image
        expected_rtmr3="<96-hex-char-rtmr3>",  # the application release you reviewed
        require_measurement_pins=True,
    ),
)
```

The current RTMR3 is shown on https://malibu.tech/verify and in `malibu-verify tee --json` ([MalibuAI/malibu-core](https://github.com/MalibuAI/malibu-core), `verify/`). To tie it to reviewed source, check the deployment's `app_compose.json` with `deploy/tee/verify_app_compose.py` (see `deploy/tee/README.md`). It changes with each release, so re-pin when Malibu deploys.

An empty string is a malformed pin and fails verification; leave a field unset instead. `expected_confinement_hash` pins are checked against `report_data[32:64]`, which the guest supplies, so they never count toward code identity.

The SDKs accept only these TD attribute bits: SEPT_VE_DISABLE (28), PKS (30), KL (31) and PERFMON (63). That is stricter than the `malibu-verify` CLI, which rejects only DEBUG, the reserved TD-under-debug bits and MIGRATABLE. If Malibu's CVM ever sets another attribute bit, the CLI would still pass while every SDK client fails closed until the SDK allows that bit.

For local unattested development servers on loopback (`http://127.0.0.1:...` or `http://localhost:...`), pass `verify_attestation=False`.

### App identity (`MALIBU_TEE_APP_IDENTITY`)

`MALIBU_TEE_APP_IDENTITY` pins Malibu's app rather than one release: MRTD and RTMR0-2 (the reference dstack image), plus the dstack `app-id` and KMS `key-provider` id that the image writes into RTMR3, with `require_app_identity=True`. The SDK replays the attestation's `event_log` with SHA-384, requires it to reproduce RTMR0-3 of the DCAP-verified quote, and requires exactly one digest-verified `compose-hash`, `app-id` and `key-provider` event. `app_identity_pinned` is `True` only when all of that holds and both ids match; the verified ids are returned as `app_id` and `key_provider_id`. The event log is read only when an app-identity field is set, so other policies behave as before.

```python
from malibu_sdk import MALIBU_TEE_APP_IDENTITY, create_httpx_client

http_client = create_httpx_client(attestation_policy=MALIBU_TEE_APP_IDENTITY)
```

It proves the endpoint is a CVM of Malibu's app, on the reference dstack image, configured to take its keys from the pinned KMS (this rests on assumptions about the dstack image and the KMS, listed in APP-IDENTITY.md). It does not prove which release runs: the compose hashes that app's owner has authorized in that KMS decide that, not the client, so `code_identity_pinned` stays `False`. Add an RTMR3 pin for exact code identity. It is opt-in: a dstack OS image upgrade changes MRTD/RTMR0-2. Rule and reference values: `sdk/reference/APP-IDENTITY.md` and `sdk/reference/malibu-tee-reference.json`.

## Security Properties & Trust Model

- RFC 9180 HPKE (`DHKEM(X25519, HKDF-SHA256)` / `HKDF-SHA256` / `AES-256-GCM`) request encryption and derived `AES-256-GCM` streaming response decryption with authenticated end-of-stream framing.
- Thread-safe / async-safe bounded-TTL key caching, single-flight refresh, and transparent one-shot retry on HTTP 422 key rotation.
- Offline Intel DCAP ECDSA-P256 verification against the pinned Intel SGX Root CA. Note: Intel PCS TCB level and PCK CRL revocation collateral are not evaluated offline (`tcb_status="not_evaluated"`). By default, attestation verifies genuine Intel TDX hardware and key binding only, not code identity; pin MRTD and RTMR0-3 with `require_measurement_pins` for that.
- HTTPS-only by default (plain HTTP is rejected for all non-loopback hosts).
- Bodyless requests (such as `GET /v1/models`) and plaintext HTTP >= 400 error responses without `Ehbp-Response-Nonce` are protected by TLS only, not EHBP framing.
- Redirect blocking on key discovery, attestation, and encrypted inference requests.
- Bounded response reads for key discovery and attestation endpoints.
- Never logs API keys, prompts, or completions.
