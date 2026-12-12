"""Drop-in sync and async httpx transports for RFC 9458 EHBP encrypted inference."""

from __future__ import annotations

import json
from typing import Any

import httpx

from .attestation import AttestationPolicy
from .ehbp import (
    ENCAPSULATED_KEY_HEADER,
    KEY_CONFIG_PROBLEM_TYPE,
    PROBLEM_JSON_MEDIA_TYPE,
    RESPONSE_NONCE_HEADER,
    AsyncEHBPDecryptStream,
    EHBPDecryptStream,
    ResponseAEAD,
    derive_response_keys,
    is_media_type,
    is_reserved_ehbp_header,
    parse_response_nonce_headers,
    seal_request_body,
)
from .errors import EHBPErrorCode, MalibuEHBPError
from .key_manager import (
    DEFAULT_DISCOVERY_TIMEOUT_S,
    DEFAULT_KEY_TTL_S,
    DEFAULT_MALIBU_ORIGIN,
    AsyncMalibuKeyManager,
    MalibuKeyManager,
    same_origin,
)

MALIBU_BASE_URL = f"{DEFAULT_MALIBU_ORIGIN}/v1"
MALIBU_ANTHROPIC_BASE_URL = DEFAULT_MALIBU_ORIGIN
_MAX_PROBLEM_DETAILS_BYTES = 64 * 1024


def _validate_request(origin: httpx.URL, request: httpx.Request) -> None:
    if request.url.username or request.url.password:
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_INPUT, "request URL must not include credentials"
        )
    if not same_origin(origin, request.url):
        raise MalibuEHBPError(
            EHBPErrorCode.INVALID_INPUT,
            f"request origin {request.url.scheme}://{request.url.netloc.decode('ascii')} "
            f"does not match configured Malibu origin {origin}",
        )
    for name in request.headers.keys():
        if is_reserved_ehbp_header(name):
            raise MalibuEHBPError(
                EHBPErrorCode.INVALID_INPUT,
                f"reserved EHBP header cannot be set by callers: {name}",
            )


def _strip_content_headers(headers: httpx.Headers) -> list[tuple[bytes, bytes]]:
    return [
        (k, v)
        for k, v in headers.raw
        if k.lower() not in (b"content-length", b"content-encoding")
    ]


def _content_encoded(headers: httpx.Headers) -> bool:
    return any(v.strip().lower() not in ("", "identity") for v in headers.get_list("content-encoding"))


def _build_encrypted_request(
    request: httpx.Request, encap_key_hex: str, ciphertext: bytes
) -> httpx.Request:
    filtered = [
        (k, v)
        for k, v in request.headers.raw
        if k.lower() not in (b"content-length", b"transfer-encoding", b"accept-encoding")
    ]
    filtered.append((ENCAPSULATED_KEY_HEADER.encode("ascii"), encap_key_hex.encode("ascii")))
    # The response body is EHBP frames, decrypted straight from the transport stream, so it
    # must arrive without Content-Encoding (httpx would otherwise ask for gzip).
    filtered.append((b"accept-encoding", b"identity"))
    return httpx.Request(
        method=request.method,
        url=request.url,
        headers=httpx.Headers(filtered),
        content=ciphertext,
        extensions=dict(request.extensions),
    )


def _parse_problem_key_config(body: bytes) -> tuple[bool, str]:
    try:
        parsed = json.loads(body.decode("utf-8"))
    except Exception:
        return False, ""
    if isinstance(parsed, dict) and parsed.get("type") == KEY_CONFIG_PROBLEM_TYPE:
        title = parsed.get("title")
        return True, title if isinstance(title, str) and title else "key configuration mismatch"
    return False, ""


def _build_response_aead(
    resp: httpx.Response, exported_secret: bytes, request_enc: bytes
) -> ResponseAEAD:
    nonce_values = resp.headers.get_list(RESPONSE_NONCE_HEADER)
    response_nonce = parse_response_nonce_headers(nonce_values)
    km = derive_response_keys(exported_secret, request_enc, response_nonce)
    try:
        return ResponseAEAD(km)
    finally:
        km.zeroize()


class MalibuHTTPXTransport(httpx.BaseTransport):
    """Sync httpx.BaseTransport that transparently encrypts requests and decrypts responses via EHBP."""

    def __init__(
        self,
        *,
        base_url: str = DEFAULT_MALIBU_ORIGIN,
        verify_attestation: bool = True,
        attestation_policy: AttestationPolicy | None = None,
        key_ttl_s: float = DEFAULT_KEY_TTL_S,
        discovery_timeout_s: float = DEFAULT_DISCOVERY_TIMEOUT_S,
        keys_query: str = "",
        transport: httpx.BaseTransport | None = None,
        key_manager: MalibuKeyManager | None = None,
    ) -> None:
        self._transport = transport or httpx.HTTPTransport()
        self._owns_transport = transport is None
        self._key_manager = key_manager or MalibuKeyManager(
            base_url=base_url,
            verify_attestation=verify_attestation,
            attestation_policy=attestation_policy,
            key_ttl_s=key_ttl_s,
            discovery_timeout_s=discovery_timeout_s,
            keys_query=keys_query,
            transport=self._transport,
        )
        self._owns_key_manager = key_manager is None

    @property
    def key_manager(self) -> MalibuKeyManager:
        return self._key_manager

    def close(self) -> None:
        if self._owns_key_manager:
            self._key_manager.close()
        if self._owns_transport:
            self._transport.close()

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        _validate_request(self._key_manager.origin, request)
        plaintext = request.read()

        # Bodyless requests (e.g. GET /v1/models) pass through unencrypted with redirect blocking.
        if not plaintext:
            resp = self._transport.handle_request(request)
            if 300 <= resp.status_code < 400:
                resp.close()
                raise MalibuEHBPError(
                    EHBPErrorCode.UNEXPECTED_REDIRECT,
                    f"unexpected redirect ({resp.status_code}) on request",
                )
            return resp

        for attempt in range(2):
            state = self._key_manager.get_key(force_refresh=False)
            sealed = seal_request_body(state.key_config.public_key, plaintext)
            try:
                enc_req = _build_encrypted_request(request, sealed.encap_key_hex, sealed.ciphertext)
                resp = self._transport.handle_request(enc_req)

                if resp.status_code == 422 and is_media_type(
                    resp.headers.get("content-type"), PROBLEM_JSON_MEDIA_TYPE
                ):
                    body = bytearray()
                    too_large = False
                    for chunk in resp.iter_bytes():
                        if len(body) + len(chunk) > _MAX_PROBLEM_DETAILS_BYTES:
                            too_large = True
                            break
                        body.extend(chunk)
                    if too_large:
                        resp.close()
                        raise MalibuEHBPError(
                            EHBPErrorCode.CHUNK_TOO_LARGE,
                            f"problem details response exceeded {_MAX_PROBLEM_DETAILS_BYTES} bytes",
                        )
                    resp.close()
                    mismatch, title = _parse_problem_key_config(bytes(body))
                    if mismatch:
                        if attempt == 0:
                            self._key_manager.refresh_stale_key(state.key_config.fingerprint)
                            continue
                        raise MalibuEHBPError(EHBPErrorCode.KEY_CONFIG_MISMATCH, title)
                    # The body was read decoded, so its Content-Encoding no longer applies.
                    problem = httpx.Response(
                        status_code=resp.status_code,
                        headers=httpx.Headers(_strip_content_headers(resp.headers)),
                        content=bytes(body),
                        extensions=resp.extensions,
                    )
                    if not resp.headers.get_list(RESPONSE_NONCE_HEADER):
                        return problem
                    if _content_encoded(resp.headers):
                        raise MalibuEHBPError(
                            EHBPErrorCode.INVALID_INPUT, "encrypted response must not carry a Content-Encoding"
                        )
                    resp = problem  # an encrypted problem response: authenticate and decrypt it below

                if 300 <= resp.status_code < 400:
                    resp.close()
                    raise MalibuEHBPError(
                        EHBPErrorCode.UNEXPECTED_REDIRECT,
                        f"unexpected redirect ({resp.status_code}) in response to encrypted request",
                    )

                if resp.status_code >= 400 and not resp.headers.get_list(RESPONSE_NONCE_HEADER):
                    return resp

                if resp.status_code in (204, 205):
                    resp.close()
                    raise MalibuEHBPError(
                        EHBPErrorCode.FRAMING_TRUNCATED,
                        f"status {resp.status_code} cannot carry an authenticated frame",
                    )

                if _content_encoded(resp.headers):
                    resp.close()
                    raise MalibuEHBPError(
                        EHBPErrorCode.INVALID_INPUT, "encrypted response must not carry a Content-Encoding"
                    )
                try:
                    aead = _build_response_aead(resp, bytes(sealed.exported_secret), sealed.request_enc)
                except Exception:
                    resp.close()
                    raise

                decrypted_stream = EHBPDecryptStream(
                    resp.stream,  # type: ignore[arg-type]
                    aead,
                    require_frame=resp.status_code < 400,
                    require_final_frame=True,
                )
                return httpx.Response(
                    status_code=resp.status_code,
                    headers=httpx.Headers(_strip_content_headers(resp.headers)),
                    stream=decrypted_stream,
                    extensions=resp.extensions,
                )
            finally:
                sealed.zeroize()

        raise MalibuEHBPError(EHBPErrorCode.KEY_CONFIG_MISMATCH, "key rotation retry exhausted")


class AsyncMalibuHTTPXTransport(httpx.AsyncBaseTransport):
    """Async httpx.AsyncBaseTransport that transparently encrypts requests and decrypts responses via EHBP."""

    def __init__(
        self,
        *,
        base_url: str = DEFAULT_MALIBU_ORIGIN,
        verify_attestation: bool = True,
        attestation_policy: AttestationPolicy | None = None,
        key_ttl_s: float = DEFAULT_KEY_TTL_S,
        discovery_timeout_s: float = DEFAULT_DISCOVERY_TIMEOUT_S,
        keys_query: str = "",
        transport: httpx.AsyncBaseTransport | None = None,
        key_manager: AsyncMalibuKeyManager | None = None,
    ) -> None:
        self._transport = transport or httpx.AsyncHTTPTransport()
        self._owns_transport = transport is None
        self._key_manager = key_manager or AsyncMalibuKeyManager(
            base_url=base_url,
            verify_attestation=verify_attestation,
            attestation_policy=attestation_policy,
            key_ttl_s=key_ttl_s,
            discovery_timeout_s=discovery_timeout_s,
            keys_query=keys_query,
            transport=self._transport,
        )
        self._owns_key_manager = key_manager is None

    @property
    def key_manager(self) -> AsyncMalibuKeyManager:
        return self._key_manager

    async def aclose(self) -> None:
        if self._owns_key_manager:
            await self._key_manager.aclose()
        if self._owns_transport:
            await self._transport.aclose()

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        _validate_request(self._key_manager.origin, request)
        plaintext = await request.aread()

        if not plaintext:
            resp = await self._transport.handle_async_request(request)
            if 300 <= resp.status_code < 400:
                await resp.aclose()
                raise MalibuEHBPError(
                    EHBPErrorCode.UNEXPECTED_REDIRECT,
                    f"unexpected redirect ({resp.status_code}) on request",
                )
            return resp

        for attempt in range(2):
            state = await self._key_manager.get_key(force_refresh=False)
            sealed = seal_request_body(state.key_config.public_key, plaintext)
            try:
                enc_req = _build_encrypted_request(request, sealed.encap_key_hex, sealed.ciphertext)
                resp = await self._transport.handle_async_request(enc_req)

                if resp.status_code == 422 and is_media_type(
                    resp.headers.get("content-type"), PROBLEM_JSON_MEDIA_TYPE
                ):
                    body = bytearray()
                    too_large = False
                    async for chunk in resp.aiter_bytes():
                        if len(body) + len(chunk) > _MAX_PROBLEM_DETAILS_BYTES:
                            too_large = True
                            break
                        body.extend(chunk)
                    if too_large:
                        await resp.aclose()
                        raise MalibuEHBPError(
                            EHBPErrorCode.CHUNK_TOO_LARGE,
                            f"problem details response exceeded {_MAX_PROBLEM_DETAILS_BYTES} bytes",
                        )
                    await resp.aclose()
                    mismatch, title = _parse_problem_key_config(bytes(body))
                    if mismatch:
                        if attempt == 0:
                            await self._key_manager.refresh_stale_key(state.key_config.fingerprint)
                            continue
                        raise MalibuEHBPError(EHBPErrorCode.KEY_CONFIG_MISMATCH, title)
                    # The body was read decoded, so its Content-Encoding no longer applies.
                    problem = httpx.Response(
                        status_code=resp.status_code,
                        headers=httpx.Headers(_strip_content_headers(resp.headers)),
                        content=bytes(body),
                        extensions=resp.extensions,
                    )
                    if not resp.headers.get_list(RESPONSE_NONCE_HEADER):
                        return problem
                    if _content_encoded(resp.headers):
                        raise MalibuEHBPError(
                            EHBPErrorCode.INVALID_INPUT, "encrypted response must not carry a Content-Encoding"
                        )
                    resp = problem  # an encrypted problem response: authenticate and decrypt it below

                if 300 <= resp.status_code < 400:
                    await resp.aclose()
                    raise MalibuEHBPError(
                        EHBPErrorCode.UNEXPECTED_REDIRECT,
                        f"unexpected redirect ({resp.status_code}) in response to encrypted request",
                    )

                if resp.status_code >= 400 and not resp.headers.get_list(RESPONSE_NONCE_HEADER):
                    return resp

                if resp.status_code in (204, 205):
                    await resp.aclose()
                    raise MalibuEHBPError(
                        EHBPErrorCode.FRAMING_TRUNCATED,
                        f"status {resp.status_code} cannot carry an authenticated frame",
                    )

                if _content_encoded(resp.headers):
                    await resp.aclose()
                    raise MalibuEHBPError(
                        EHBPErrorCode.INVALID_INPUT, "encrypted response must not carry a Content-Encoding"
                    )
                try:
                    aead = _build_response_aead(resp, bytes(sealed.exported_secret), sealed.request_enc)
                except Exception:
                    await resp.aclose()
                    raise

                decrypted_stream = AsyncEHBPDecryptStream(
                    resp.stream,  # type: ignore[arg-type]
                    aead,
                    require_frame=resp.status_code < 400,
                    require_final_frame=True,
                )
                return httpx.Response(
                    status_code=resp.status_code,
                    headers=httpx.Headers(_strip_content_headers(resp.headers)),
                    stream=decrypted_stream,
                    extensions=resp.extensions,
                )
            finally:
                sealed.zeroize()

        raise MalibuEHBPError(EHBPErrorCode.KEY_CONFIG_MISMATCH, "key rotation retry exhausted")


def create_httpx_client(
    *,
    base_url: str = DEFAULT_MALIBU_ORIGIN,
    verify_attestation: bool = True,
    attestation_policy: AttestationPolicy | None = None,
    key_ttl_s: float = DEFAULT_KEY_TTL_S,
    discovery_timeout_s: float = DEFAULT_DISCOVERY_TIMEOUT_S,
    keys_query: str = "",
    transport: httpx.BaseTransport | None = None,
    key_manager: MalibuKeyManager | None = None,
    timeout: float | httpx.Timeout = 60.0,
    **client_kwargs: Any,
) -> httpx.Client:
    """Create a drop-in sync httpx.Client for OpenAI(http_client=...) or Anthropic(http_client=...)."""
    ehbp_transport = MalibuHTTPXTransport(
        base_url=base_url,
        verify_attestation=verify_attestation,
        attestation_policy=attestation_policy,
        key_ttl_s=key_ttl_s,
        discovery_timeout_s=discovery_timeout_s,
        keys_query=keys_query,
        transport=transport,
        key_manager=key_manager,
    )
    client_kwargs.pop("follow_redirects", None)
    return httpx.Client(
        transport=ehbp_transport,
        follow_redirects=False,
        timeout=timeout,
        **client_kwargs,
    )


def create_async_httpx_client(
    *,
    base_url: str = DEFAULT_MALIBU_ORIGIN,
    verify_attestation: bool = True,
    attestation_policy: AttestationPolicy | None = None,
    key_ttl_s: float = DEFAULT_KEY_TTL_S,
    discovery_timeout_s: float = DEFAULT_DISCOVERY_TIMEOUT_S,
    keys_query: str = "",
    transport: httpx.AsyncBaseTransport | None = None,
    key_manager: AsyncMalibuKeyManager | None = None,
    timeout: float | httpx.Timeout = 60.0,
    **client_kwargs: Any,
) -> httpx.AsyncClient:
    """Create a drop-in async httpx.AsyncClient for AsyncOpenAI(http_client=...) or AsyncAnthropic(http_client=...)."""
    ehbp_transport = AsyncMalibuHTTPXTransport(
        base_url=base_url,
        verify_attestation=verify_attestation,
        attestation_policy=attestation_policy,
        key_ttl_s=key_ttl_s,
        discovery_timeout_s=discovery_timeout_s,
        keys_query=keys_query,
        transport=transport,
        key_manager=key_manager,
    )
    client_kwargs.pop("follow_redirects", None)
    return httpx.AsyncClient(
        transport=ehbp_transport,
        follow_redirects=False,
        timeout=timeout,
        **client_kwargs,
    )
