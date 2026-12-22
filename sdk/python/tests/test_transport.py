from __future__ import annotations

import gzip
import json
import os
import struct
from pathlib import Path

import httpx
import pytest

from malibu_sdk import (
    ATTESTATION_PATH,
    ENCAPSULATED_KEY_HEADER,
    EXPORT_LABEL,
    EXPORT_LENGTH,
    HPKE_REQUEST_INFO,
    KEY_CONFIG_PROBLEM_TYPE,
    KEYS_MEDIA_TYPE,
    KEYS_PATH,
    PROBLEM_JSON_MEDIA_TYPE,
    RESPONSE_NONCE_HEADER,
    AttestationPolicy,
    EHBPErrorCode,
    MalibuEHBPError,
    ResponseAEAD,
    create_async_httpx_client,
    create_httpx_client,
    derive_response_keys,
    setup_base_recipient,
)

VECTORS = json.loads(
    (Path(__file__).resolve().parents[2] / "test-vectors" / "ehbp-vectors.json").read_text("utf-8")
)
PRIV_KEY = bytes.fromhex(VECTORS["key_config"]["private_key_hex"])
PUB_KEY = bytes.fromhex(VECTORS["key_config"]["public_key_hex"])
OHTTP_KEYS = bytes.fromhex(VECTORS["key_config"]["ohttp_keys_hex"])


def _decrypt_server_request(enc_hex: str, body: bytes) -> tuple[str, bytes, bytes]:
    enc = bytes.fromhex(enc_hex)
    recipient = setup_base_recipient(enc, PRIV_KEY, PUB_KEY, HPKE_REQUEST_INFO)
    parts: list[bytes] = []
    off = 0
    while off < len(body):
        (length,) = struct.unpack(">I", body[off : off + 4])
        off += 4
        parts.append(recipient.open(b"", body[off : off + length]))
        off += length
    exported = recipient.export_secret(EXPORT_LABEL, EXPORT_LENGTH)
    recipient.zeroize()
    return b"".join(parts).decode("utf-8"), exported, enc


def _encrypt_server_response(exported: bytes, enc: bytes, chunks: list[bytes]) -> tuple[str, bytes]:
    nonce = os.urandom(32)
    km = derive_response_keys(exported, enc, nonce)
    aead = ResponseAEAD(km)
    out = bytearray()
    for c in chunks:
        ct = aead.seal(c)
        out.extend(struct.pack(">I", len(ct)))
        out.extend(ct)
    final_ct = aead.seal(b"")
    out.extend(struct.pack(">I", len(final_ct)))
    out.extend(final_ct)
    km.zeroize()
    aead.zeroize()
    return nonce.hex(), bytes(out)


def _make_mock_handler(counters: dict[str, int], *, rotate_once: bool = False):
    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == KEYS_PATH:
            counters["keys"] = counters.get("keys", 0) + 1
            return httpx.Response(200, content=OHTTP_KEYS, headers={"content-type": KEYS_MEDIA_TYPE})
        if request.url.path == ATTESTATION_PATH:
            counters["att"] = counters.get("att", 0) + 1
            return httpx.Response(200, json=VECTORS["tdx_attestation"]["bundle"])

        counters["posts"] = counters.get("posts", 0) + 1
        if rotate_once and counters["posts"] == 1:
            return httpx.Response(
                422,
                json={"type": KEY_CONFIG_PROBLEM_TYPE, "title": "stale key rotated"},
                headers={"content-type": PROBLEM_JSON_MEDIA_TYPE},
            )

        enc_hex = request.headers[ENCAPSULATED_KEY_HEADER]
        plaintext, exported, enc = _decrypt_server_request(enc_hex, request.read())
        payload = json.loads(plaintext)
        if payload.get("stream"):
            sse = [
                b'data: {"choices":[{"delta":{"content":"Hi"}}]}\n\n',
                b"data: [DONE]\n\n",
            ]
            nonce_hex, body = _encrypt_server_response(exported, enc, sse)
            return httpx.Response(
                200,
                content=body,
                headers={
                    "content-type": "text/event-stream",
                    RESPONSE_NONCE_HEADER: nonce_hex,
                },
            )
        nonce_hex, body = _encrypt_server_response(
            exported, enc, [json.dumps({"id": "chatcmpl-ok", "echo": payload}).encode("utf-8")]
        )
        return httpx.Response(
            200,
            content=body,
            headers={
                "content-type": "application/json",
                RESPONSE_NONCE_HEADER: nonce_hex,
            },
        )

    return handler


def test_sync_client_non_streaming_and_sse_streaming() -> None:
    counters: dict[str, int] = {}
    mock = httpx.MockTransport(_make_mock_handler(counters))
    with create_httpx_client(
        base_url="https://api.malibu.tech/v1",
        verify_attestation=False,
        transport=mock,
    ) as client:
        r1 = client.post(
            "https://api.malibu.tech/v1/chat/completions",
            json={"model": "deepseek-v4.1-flash-uncensored-tee", "stream": False},
        )
        assert r1.status_code == 200
        assert r1.json()["id"] == "chatcmpl-ok"

        with client.stream(
            "POST",
            "https://api.malibu.tech/v1/chat/completions",
            json={"model": "deepseek-v4.1-flash-uncensored-tee", "stream": True},
        ) as r2:
            assert r2.status_code == 200
            text = b"".join(r2.iter_bytes()).decode("utf-8")
            assert '"content":"Hi"' in text
            assert "[DONE]" in text

    assert counters["keys"] == 1


@pytest.mark.asyncio
async def test_async_client_streaming_and_key_rotation() -> None:
    counters: dict[str, int] = {}
    mock = httpx.MockTransport(_make_mock_handler(counters, rotate_once=True))
    async with create_async_httpx_client(
        base_url="https://api.malibu.tech/v1",
        verify_attestation=False,
        transport=mock,
    ) as client:
        r = await client.post(
            "https://api.malibu.tech/v1/chat/completions",
            json={"model": "glm-5.3-flash-uncensored", "stream": False},
        )
        assert r.status_code == 200
        assert r.json()["id"] == "chatcmpl-ok"

    assert counters["keys"] == 2
    assert counters["posts"] == 2


def test_https_only_enforced_except_loopback() -> None:
    with pytest.raises(MalibuEHBPError) as exc_info:
        create_httpx_client(base_url="http://api.malibu.tech/v1")
    assert exc_info.value.code == EHBPErrorCode.INSECURE_TRANSPORT

    c1 = create_httpx_client(base_url="http://127.0.0.1:8080/v1")
    c1.close()
    c2 = create_httpx_client(base_url="http://localhost:8080/v1")
    c2.close()


def test_redirects_blocked() -> None:
    mock = httpx.MockTransport(
        lambda req: httpx.Response(302, headers={"location": "https://evil.example/"})
    )
    with create_httpx_client(
        base_url="https://api.malibu.tech/v1",
        verify_attestation=False,
        transport=mock,
    ) as client:
        with pytest.raises(MalibuEHBPError) as exc_info:
            client.post("https://api.malibu.tech/v1/chat/completions", json={"model": "x"})
        assert exc_info.value.code == EHBPErrorCode.UNEXPECTED_REDIRECT


def test_reserved_ehbp_header_rejected() -> None:
    mock = httpx.MockTransport(lambda req: httpx.Response(200, content=b"ok"))
    with create_httpx_client(
        base_url="https://api.malibu.tech/v1",
        verify_attestation=False,
        transport=mock,
    ) as client:
        with pytest.raises(MalibuEHBPError) as exc_info:
            client.post(
                "https://api.malibu.tech/v1/chat/completions",
                headers={ENCAPSULATED_KEY_HEADER: "00" * 32},
                json={"model": "x"},
            )
        assert exc_info.value.code == EHBPErrorCode.INVALID_INPUT


def test_attestation_failure_fails_closed() -> None:
    def handler(req: httpx.Request) -> httpx.Response:
        if req.url.path == KEYS_PATH:
            return httpx.Response(200, content=OHTTP_KEYS, headers={"content-type": KEYS_MEDIA_TYPE})
        if req.url.path == ATTESTATION_PATH:
            return httpx.Response(200, json={**VECTORS["tdx_attestation"]["bundle"], "attested": False})
        raise AssertionError("inference endpoint must never be called when attestation fails")

    with create_httpx_client(
        base_url="https://api.malibu.tech/v1",
        verify_attestation=True,
        transport=httpx.MockTransport(handler),
    ) as client:
        with pytest.raises(MalibuEHBPError) as exc_info:
            client.post("https://api.malibu.tech/v1/chat/completions", json={"model": "x"})
        assert exc_info.value.code == EHBPErrorCode.ATTESTATION_FAILED


def _keys_or_none(request: httpx.Request) -> httpx.Response | None:
    if request.url.path == KEYS_PATH:
        return httpx.Response(200, content=OHTTP_KEYS, headers={"content-type": KEYS_MEDIA_TYPE})
    return None


def test_encrypted_problem_response_is_authenticated_and_decrypted() -> None:
    problem = {"type": "https://malibu.tech/problems/invalid-request", "title": "bad request"}

    def handler(request: httpx.Request) -> httpx.Response:
        keys = _keys_or_none(request)
        if keys is not None:
            return keys
        _, exported, enc = _decrypt_server_request(request.headers[ENCAPSULATED_KEY_HEADER], request.read())
        nonce_hex, body = _encrypt_server_response(exported, enc, [json.dumps(problem).encode("utf-8")])
        return httpx.Response(
            422, content=body, headers={"content-type": PROBLEM_JSON_MEDIA_TYPE, RESPONSE_NONCE_HEADER: nonce_hex}
        )

    with create_httpx_client(
        base_url="https://api.malibu.tech/v1", verify_attestation=False, transport=httpx.MockTransport(handler)
    ) as client:
        r = client.post("https://api.malibu.tech/v1/chat/completions", json={"model": "m"})
        assert r.status_code == 422
        assert r.json() == problem


def test_plaintext_problem_response_passes_through() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        keys = _keys_or_none(request)
        if keys is not None:
            return keys
        return httpx.Response(422, json={"title": "plain"}, headers={"content-type": PROBLEM_JSON_MEDIA_TYPE})

    with create_httpx_client(
        base_url="https://api.malibu.tech/v1", verify_attestation=False, transport=httpx.MockTransport(handler)
    ) as client:
        r = client.post("https://api.malibu.tech/v1/chat/completions", json={"model": "m"})
        assert r.status_code == 422
        assert r.json() == {"title": "plain"}


def test_encrypted_requests_ask_for_identity_and_refuse_encoded_responses() -> None:
    seen: list[str] = []

    def handler(request: httpx.Request) -> httpx.Response:
        keys = _keys_or_none(request)
        if keys is not None:
            return keys
        seen.append(request.headers.get("accept-encoding", ""))
        _, exported, enc = _decrypt_server_request(request.headers[ENCAPSULATED_KEY_HEADER], request.read())
        nonce_hex, body = _encrypt_server_response(exported, enc, [b"{}"])
        # A hop that gzips the EHBP frames anyway (real gzip, so the mock transport can read it).
        return httpx.Response(
            200, content=gzip.compress(body), headers={"content-encoding": "gzip", RESPONSE_NONCE_HEADER: nonce_hex}
        )

    with create_httpx_client(
        base_url="https://api.malibu.tech/v1", verify_attestation=False, transport=httpx.MockTransport(handler)
    ) as client:
        with pytest.raises(MalibuEHBPError) as err:
            client.post("https://api.malibu.tech/v1/chat/completions", json={"model": "m"})
        assert err.value.code == EHBPErrorCode.INVALID_INPUT
    assert seen == ["identity"]


def test_content_encoded_encrypted_problem_response_is_refused() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        keys = _keys_or_none(request)
        if keys is not None:
            return keys
        _, exported, enc = _decrypt_server_request(request.headers[ENCAPSULATED_KEY_HEADER], request.read())
        nonce_hex, body = _encrypt_server_response(exported, enc, [b'{"title":"x"}'])
        return httpx.Response(
            422,
            content=gzip.compress(body),
            headers={
                "content-type": PROBLEM_JSON_MEDIA_TYPE,
                "content-encoding": "gzip",
                RESPONSE_NONCE_HEADER: nonce_hex,
            },
        )

    with create_httpx_client(
        base_url="https://api.malibu.tech/v1", verify_attestation=False, transport=httpx.MockTransport(handler)
    ) as client:
        with pytest.raises(MalibuEHBPError) as err:
            client.post("https://api.malibu.tech/v1/chat/completions", json={"model": "m"})
        assert err.value.code == EHBPErrorCode.INVALID_INPUT


@pytest.mark.asyncio
async def test_async_content_encoded_encrypted_problem_response_is_refused() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        keys = _keys_or_none(request)
        if keys is not None:
            return keys
        _, exported, enc = _decrypt_server_request(request.headers[ENCAPSULATED_KEY_HEADER], request.read())
        nonce_hex, body = _encrypt_server_response(exported, enc, [b'{"title":"x"}'])
        return httpx.Response(
            422,
            content=gzip.compress(body),
            headers={
                "content-type": PROBLEM_JSON_MEDIA_TYPE,
                "content-encoding": "gzip",
                RESPONSE_NONCE_HEADER: nonce_hex,
            },
        )

    async with create_async_httpx_client(
        base_url="https://api.malibu.tech/v1", verify_attestation=False, transport=httpx.MockTransport(handler)
    ) as client:
        with pytest.raises(MalibuEHBPError) as err:
            await client.post("https://api.malibu.tech/v1/chat/completions", json={"model": "m"})
        assert err.value.code == EHBPErrorCode.INVALID_INPUT


def test_attestation_uses_the_same_model_query_as_keys() -> None:
    seen: list[str] = []

    def handler(req: httpx.Request) -> httpx.Response:
        seen.append(f"{req.url.path}?{req.url.query.decode()}")
        if req.url.path == KEYS_PATH:
            return httpx.Response(200, content=OHTTP_KEYS, headers={"content-type": KEYS_MEDIA_TYPE})
        return httpx.Response(200, json={**VECTORS["tdx_attestation"]["bundle"], "attested": False})

    with create_httpx_client(
        base_url="https://api.malibu.tech/v1",
        verify_attestation=True,
        keys_query="model=some-tee-model",
        transport=httpx.MockTransport(handler),
    ) as client:
        with pytest.raises(MalibuEHBPError):
            client.post("https://api.malibu.tech/v1/chat/completions", json={"model": "x"})
    assert seen == [f"{KEYS_PATH}?model=some-tee-model", f"{ATTESTATION_PATH}?model=some-tee-model"]


@pytest.mark.asyncio
async def test_async_attestation_uses_the_same_model_query_as_keys() -> None:
    seen: list[str] = []

    def handler(req: httpx.Request) -> httpx.Response:
        seen.append(f"{req.url.path}?{req.url.query.decode()}")
        if req.url.path == KEYS_PATH:
            return httpx.Response(200, content=OHTTP_KEYS, headers={"content-type": KEYS_MEDIA_TYPE})
        return httpx.Response(200, json={**VECTORS["tdx_attestation"]["bundle"], "attested": False})

    async with create_async_httpx_client(
        base_url="https://api.malibu.tech/v1",
        verify_attestation=True,
        keys_query="model=some-tee-model",
        transport=httpx.MockTransport(handler),
    ) as client:
        with pytest.raises(MalibuEHBPError):
            await client.post("https://api.malibu.tech/v1/chat/completions", json={"model": "x"})
    assert seen == [f"{KEYS_PATH}?model=some-tee-model", f"{ATTESTATION_PATH}?model=some-tee-model"]
