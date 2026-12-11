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
    model="deepseek-v4.1-flash-uncensored-tee",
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
    model="deepseek-v4.1-flash-uncensored-tee",
    max_tokens=256,
    messages=[{"role": "user", "content": "Hello from an encrypted channel."}],
)
print(msg.content)
```

## Intel TDX DCAP Attestation & Pinning

By default (`verify_attestation=True`), the SDK fetches `/.well-known/hpke-keys` and `/v1/ehbp/attestation`, verifies the full Intel DCAP ECDSA-P256 quote signature, Intel TD Quoting Enclave (`TD_QE`) identity, PCK certificate chain to the pinned Intel SGX Root CA, TD policy (non-debug, non-migratable, Intel-signed TDX module), and constant-time `report_data` binding to `SHA256(ohttp-keys)`.

To enforce strict enclave code identity pinning in addition to Intel hardware verification, pin hardware measurement registers (`expected_mrtd`, `expected_rtmr0` through `expected_rtmr3`) and set `require_measurement_pins=True` (you can also pin `expected_confinement_hash`):

```python
from malibu_sdk import AttestationPolicy, create_httpx_client

http_client = create_httpx_client(
    verify_attestation=True,
    attestation_policy=AttestationPolicy(
        expected_mrtd="<96-hex-char-mrtd>",
        expected_rtmr0="<96-hex-char-rtmr0>",
        expected_confinement_hash="<64-hex-char-hash>",
        require_measurement_pins=True,
    ),
)
```

For local unattested development servers on loopback (`http://127.0.0.1:...` or `http://localhost:...`), pass `verify_attestation=False`.

## Security Properties & Trust Model

- RFC 9180 HPKE (`DHKEM(X25519, HKDF-SHA256)` / `HKDF-SHA256` / `AES-256-GCM`) request encryption and derived `AES-256-GCM` streaming response decryption with authenticated end-of-stream framing.
- Thread-safe / async-safe bounded-TTL key caching, single-flight refresh, and transparent one-shot retry on HTTP 422 key rotation.
- Offline Intel DCAP ECDSA-P256 verification against the pinned Intel SGX Root CA. Note: Intel PCS TCB level and PCK CRL revocation collateral are not evaluated offline (`tcb_status="not_evaluated"`). By default, attestation verifies genuine Intel TDX hardware and key binding; pin `expected_mrtd` / `expected_rtmr0` through `expected_rtmr3` with `require_measurement_pins=True` for strict enclave code identity pinning.
- HTTPS-only by default (plain HTTP is rejected for all non-loopback hosts).
- Bodyless requests (such as `GET /v1/models`) and plaintext HTTP >= 400 error responses without `Ehbp-Response-Nonce` are protected by TLS only, not EHBP framing.
- Redirect blocking on key discovery, attestation, and encrypted inference requests.
- Bounded response reads for key discovery and attestation endpoints.
- Never logs API keys, prompts, or completions.
