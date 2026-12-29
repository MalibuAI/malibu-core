"""Sync and async HPKE key discovery, bounded TTL caching, single-flight refresh, and TDX attestation."""

from __future__ import annotations

import asyncio
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
import datetime
import email.utils
import json
import math
import re
import threading
import time
from urllib.parse import urlsplit

import httpx

from .attestation import (
    MAX_ATTESTATION_BYTES,
    AttestationPolicy,
    AttestationVerificationResult,
    verify_attestation_bundle,
)
from .ehbp import (
    ATTESTATION_PATH,
    KEYS_MEDIA_TYPE,
    KEYS_PATH,
    MAX_DISCOVERY_BYTES,
    ParsedOhttpKeyConfig,
    is_media_type,
    parse_ohttp_keys,
)
from .errors import EHBPErrorCode, MalibuEHBPError

DEFAULT_MALIBU_ORIGIN = "https://api.malibu.tech"
DEFAULT_KEY_TTL_S = 300.0
MIN_KEY_TTL_S = 5.0
MAX_KEY_TTL_S = 3600.0
DEFAULT_DISCOVERY_TIMEOUT_S = 10.0
DEFAULT_ATTESTATION_RETRY_AFTER_S = 5.0
MIN_ATTESTATION_RETRY_AFTER_S = 1.0
MAX_ATTESTATION_RETRY_AFTER_S = 60.0
MAX_ATTESTATION_429_RETRIES = 2
_RETRY_AFTER_DIGITS_RE = re.compile(r"^\d+$")


def parse_retry_after_s(header_value: str | None, *, wall_now: float | None = None) -> float:
    """Parse an HTTP Retry-After header (delta-seconds or HTTP-date), clamped to safe bounds."""
    if not header_value:
        return DEFAULT_ATTESTATION_RETRY_AFTER_S
    trimmed = header_value.strip()
    if not trimmed:
        return DEFAULT_ATTESTATION_RETRY_AFTER_S
    if _RETRY_AFTER_DIGITS_RE.fullmatch(trimmed):
        try:
            seconds = float(int(trimmed))
        except (ValueError, OverflowError):
            return MAX_ATTESTATION_RETRY_AFTER_S
        if not math.isfinite(seconds):
            return MAX_ATTESTATION_RETRY_AFTER_S
        return max(MIN_ATTESTATION_RETRY_AFTER_S, min(MAX_ATTESTATION_RETRY_AFTER_S, seconds))
    if not any("a" <= ch.lower() <= "z" for ch in trimmed):
        return DEFAULT_ATTESTATION_RETRY_AFTER_S
    try:
        parsed_dt = email.utils.parsedate_to_datetime(trimmed)
    except (TypeError, ValueError, IndexError):
        return DEFAULT_ATTESTATION_RETRY_AFTER_S
    if parsed_dt.tzinfo is None:
        parsed_dt = parsed_dt.replace(tzinfo=datetime.timezone.utc)
    now_ts = time.time() if wall_now is None else wall_now
    delta = parsed_dt.timestamp() - now_ts
    if not math.isfinite(delta):
        return DEFAULT_ATTESTATION_RETRY_AFTER_S
    return max(MIN_ATTESTATION_RETRY_AFTER_S, min(MAX_ATTESTATION_RETRY_AFTER_S, delta))


def is_loopback_host(hostname: str) -> bool:
    lower = hostname.lower()
    return lower in ("localhost", "127.0.0.1", "::1", "[::1]")


def parse_and_validate_origin(base_url: str) -> httpx.URL:
    parsed = urlsplit(base_url)
    if parsed.username is not None or parsed.password is not None:
        raise MalibuEHBPError(EHBPErrorCode.INVALID_INPUT, "base_url must not include credentials")
    if not parsed.scheme or not parsed.hostname:
        raise MalibuEHBPError(EHBPErrorCode.INVALID_INPUT, "base_url must include scheme and host")
    scheme = parsed.scheme.lower()
    if scheme == "https":
        pass
    elif scheme == "http" and is_loopback_host(parsed.hostname):
        pass
    else:
        raise MalibuEHBPError(
            EHBPErrorCode.INSECURE_TRANSPORT,
            f"HTTPS is required (got {scheme}://{parsed.hostname}); plain HTTP is only allowed for loopback hosts",
        )
    netloc = parsed.netloc
    return httpx.URL(f"{scheme}://{netloc}")


def same_origin(a: httpx.URL, b: httpx.URL) -> bool:
    port_a = a.port if a.port is not None else (443 if a.scheme == "https" else 80)
    port_b = b.port if b.port is not None else (443 if b.scheme == "https" else 80)
    return (
        a.scheme.lower() == b.scheme.lower()
        and (a.host or "").lower() == (b.host or "").lower()
        and port_a == port_b
    )


def _read_bounded_sync(response: httpx.Response, max_bytes: int, error_code: EHBPErrorCode) -> bytes:
    buf = bytearray()
    for chunk in response.iter_bytes():
        if not chunk:
            continue
        if len(buf) + len(chunk) > max_bytes:
            response.close()
            raise MalibuEHBPError(
                error_code,
                f"response exceeded maximum allowed size of {max_bytes} bytes",
            )
        buf.extend(chunk)
    return bytes(buf)


async def _read_bounded_async(
    response: httpx.Response, max_bytes: int, error_code: EHBPErrorCode
) -> bytes:
    buf = bytearray()
    async for chunk in response.aiter_bytes():
        if not chunk:
            continue
        if len(buf) + len(chunk) > max_bytes:
            await response.aclose()
            raise MalibuEHBPError(
                error_code,
                f"response exceeded maximum allowed size of {max_bytes} bytes",
            )
        buf.extend(chunk)
    return bytes(buf)


def _verify_raw_attestation(
    key_config: ParsedOhttpKeyConfig,
    raw_att_bytes: bytes,
    policy: AttestationPolicy,
) -> AttestationVerificationResult:
    try:
        bundle = json.loads(raw_att_bytes.decode("utf-8"))
    except Exception as exc:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED,
            "attestation response is not valid UTF-8 JSON",
        ) from exc

    result = verify_attestation_bundle(key_config.raw_config, bundle, policy)
    if not result.valid:
        raise MalibuEHBPError(
            EHBPErrorCode.ATTESTATION_FAILED,
            f"TDX attestation verification failed: {'; '.join(result.reasons)}",
        )
    return result


@dataclass(frozen=True)
class CachedKeyState:
    key_config: ParsedOhttpKeyConfig
    attestation: AttestationVerificationResult | None
    fetched_at: float
    expires_at: float


class MalibuKeyManager:
    """Thread-safe sync key manager with bounded TTL, single-flight refresh, and TDX attestation."""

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
        clock: Callable[[], float] | None = None,
        sleep: Callable[[float], None] | None = None,
    ) -> None:
        self.origin = parse_and_validate_origin(base_url)
        self._verify_attestation = verify_attestation
        self._policy = attestation_policy or AttestationPolicy()
        self._ttl_s = max(MIN_KEY_TTL_S, min(MAX_KEY_TTL_S, float(key_ttl_s)))
        self._timeout_s = float(discovery_timeout_s)
        self._keys_query = keys_query.lstrip("?")
        self._transport = transport or httpx.HTTPTransport()
        self._owns_transport = transport is None
        self._clock = clock or time.monotonic
        self._sleep = sleep or time.sleep

        self._lock = threading.Lock()
        self._cached: CachedKeyState | None = None
        self._attestation_retry_not_before = 0.0

    def _has_valid_cached_key(self) -> bool:
        if self._cached is None:
            return False
        if not self._verify_attestation:
            return True
        return self._cached.attestation is not None and self._cached.attestation.valid

    def get_cached(self) -> CachedKeyState | None:
        with self._lock:
            return self._cached

    def invalidate(self) -> None:
        with self._lock:
            self._cached = None
            self._attestation_retry_not_before = 0.0

    def close(self) -> None:
        if self._owns_transport:
            self._transport.close()

    def get_key(self, *, force_refresh: bool = False) -> CachedKeyState:
        with self._lock:
            now = self._clock()
            if not force_refresh and self._cached is not None and now < self._cached.expires_at:
                return self._cached
            if self._has_valid_cached_key() and now < self._attestation_retry_not_before:
                assert self._cached is not None
                return self._cached
            state = self._fetch_and_verify()
            self._cached = state
            return state

    def refresh_stale_key(self, stale_fingerprint: str) -> CachedKeyState:
        with self._lock:
            if (
                self._cached is not None
                and self._cached.key_config.fingerprint != stale_fingerprint
                and self._clock() < self._cached.expires_at
            ):
                return self._cached
            state = self._fetch_and_verify()
            self._cached = state
            return state

    def _discovery_get(self, path: str, query: str) -> httpx.Response:
        url = self.origin.copy_with(path=path, query=query.encode("ascii") if query else None)
        req = httpx.Request("GET", url, extensions={"timeout": {"connect": self._timeout_s, "read": self._timeout_s, "write": self._timeout_s, "pool": self._timeout_s}})
        resp = self._transport.handle_request(req)
        if 300 <= resp.status_code < 400:
            resp.close()
            raise MalibuEHBPError(
                EHBPErrorCode.UNEXPECTED_REDIRECT,
                f"unexpected redirect ({resp.status_code}) while fetching {path}",
            )
        return resp

    def _fetch_and_verify(self) -> CachedKeyState:
        keys_resp = self._discovery_get(KEYS_PATH, self._keys_query)
        try:
            if keys_resp.status_code != 200:
                raise MalibuEHBPError(
                    EHBPErrorCode.INVALID_KEY_CONFIG,
                    f"key discovery returned HTTP {keys_resp.status_code}",
                )
            ct = keys_resp.headers.get("content-type")
            if not is_media_type(ct, KEYS_MEDIA_TYPE):
                raise MalibuEHBPError(
                    EHBPErrorCode.INVALID_KEY_CONFIG,
                    f"invalid key discovery content-type: {ct or '(missing)'}",
                )
            raw_keys = _read_bounded_sync(
                keys_resp, MAX_DISCOVERY_BYTES, EHBPErrorCode.INVALID_KEY_CONFIG
            )
        finally:
            keys_resp.close()

        key_config = parse_ohttp_keys(raw_keys)
        attestation: AttestationVerificationResult | None = None

        if self._verify_attestation:
            attempt = 0
            while True:
                att_resp = self._discovery_get(ATTESTATION_PATH, self._keys_query)
                try:
                    if att_resp.status_code == 429:
                        retry_after_s = parse_retry_after_s(att_resp.headers.get("retry-after"))
                        if self._has_valid_cached_key():
                            self._attestation_retry_not_before = self._clock() + retry_after_s
                            assert self._cached is not None
                            return self._cached
                        if attempt < MAX_ATTESTATION_429_RETRIES:
                            att_resp.close()
                            self._sleep(retry_after_s)
                            attempt += 1
                            continue
                        raise MalibuEHBPError(
                            EHBPErrorCode.ATTESTATION_FAILED,
                            "attestation endpoint returned HTTP 429 (rate limited)",
                        )
                    if att_resp.status_code != 200:
                        raise MalibuEHBPError(
                            EHBPErrorCode.ATTESTATION_FAILED,
                            f"attestation endpoint returned HTTP {att_resp.status_code}",
                        )
                    raw_att = _read_bounded_sync(
                        att_resp, MAX_ATTESTATION_BYTES, EHBPErrorCode.ATTESTATION_FAILED
                    )
                    break
                finally:
                    att_resp.close()
            attestation = _verify_raw_attestation(key_config, raw_att, self._policy)

        now = self._clock()
        self._attestation_retry_not_before = 0.0
        return CachedKeyState(
            key_config=key_config,
            attestation=attestation,
            fetched_at=now,
            expires_at=now + self._ttl_s,
        )


class AsyncMalibuKeyManager:
    """Async key manager with bounded TTL, single-flight refresh, and TDX attestation."""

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
        clock: Callable[[], float] | None = None,
        sleep: Callable[[float], Awaitable[None]] | None = None,
    ) -> None:
        self.origin = parse_and_validate_origin(base_url)
        self._verify_attestation = verify_attestation
        self._policy = attestation_policy or AttestationPolicy()
        self._ttl_s = max(MIN_KEY_TTL_S, min(MAX_KEY_TTL_S, float(key_ttl_s)))
        self._timeout_s = float(discovery_timeout_s)
        self._keys_query = keys_query.lstrip("?")
        self._transport = transport or httpx.AsyncHTTPTransport()
        self._owns_transport = transport is None
        self._clock = clock or time.monotonic
        self._sleep = sleep or asyncio.sleep

        self._lock = asyncio.Lock()
        self._cached: CachedKeyState | None = None
        self._attestation_retry_not_before = 0.0

    def _has_valid_cached_key(self) -> bool:
        if self._cached is None:
            return False
        if not self._verify_attestation:
            return True
        return self._cached.attestation is not None and self._cached.attestation.valid

    def get_cached(self) -> CachedKeyState | None:
        return self._cached

    def invalidate(self) -> None:
        self._cached = None
        self._attestation_retry_not_before = 0.0

    async def aclose(self) -> None:
        if self._owns_transport:
            await self._transport.aclose()

    async def get_key(self, *, force_refresh: bool = False) -> CachedKeyState:
        now = self._clock()
        if not force_refresh and self._cached is not None and now < self._cached.expires_at:
            return self._cached
        if self._has_valid_cached_key() and now < self._attestation_retry_not_before:
            assert self._cached is not None
            return self._cached
        async with self._lock:
            now = self._clock()
            if not force_refresh and self._cached is not None and now < self._cached.expires_at:
                return self._cached
            if self._has_valid_cached_key() and now < self._attestation_retry_not_before:
                assert self._cached is not None
                return self._cached
            state = await self._fetch_and_verify()
            self._cached = state
            return state

    async def refresh_stale_key(self, stale_fingerprint: str) -> CachedKeyState:
        async with self._lock:
            if (
                self._cached is not None
                and self._cached.key_config.fingerprint != stale_fingerprint
                and self._clock() < self._cached.expires_at
            ):
                return self._cached
            state = await self._fetch_and_verify()
            self._cached = state
            return state

    async def _discovery_get(self, path: str, query: str) -> httpx.Response:
        url = self.origin.copy_with(path=path, query=query.encode("ascii") if query else None)
        req = httpx.Request("GET", url, extensions={"timeout": {"connect": self._timeout_s, "read": self._timeout_s, "write": self._timeout_s, "pool": self._timeout_s}})
        resp = await self._transport.handle_async_request(req)
        if 300 <= resp.status_code < 400:
            await resp.aclose()
            raise MalibuEHBPError(
                EHBPErrorCode.UNEXPECTED_REDIRECT,
                f"unexpected redirect ({resp.status_code}) while fetching {path}",
            )
        return resp

    async def _fetch_and_verify(self) -> CachedKeyState:
        keys_resp = await self._discovery_get(KEYS_PATH, self._keys_query)
        try:
            if keys_resp.status_code != 200:
                raise MalibuEHBPError(
                    EHBPErrorCode.INVALID_KEY_CONFIG,
                    f"key discovery returned HTTP {keys_resp.status_code}",
                )
            ct = keys_resp.headers.get("content-type")
            if not is_media_type(ct, KEYS_MEDIA_TYPE):
                raise MalibuEHBPError(
                    EHBPErrorCode.INVALID_KEY_CONFIG,
                    f"invalid key discovery content-type: {ct or '(missing)'}",
                )
            raw_keys = await _read_bounded_async(
                keys_resp, MAX_DISCOVERY_BYTES, EHBPErrorCode.INVALID_KEY_CONFIG
            )
        finally:
            await keys_resp.aclose()

        key_config = parse_ohttp_keys(raw_keys)
        attestation: AttestationVerificationResult | None = None

        if self._verify_attestation:
            attempt = 0
            while True:
                att_resp = await self._discovery_get(ATTESTATION_PATH, self._keys_query)
                try:
                    if att_resp.status_code == 429:
                        retry_after_s = parse_retry_after_s(att_resp.headers.get("retry-after"))
                        if self._has_valid_cached_key():
                            self._attestation_retry_not_before = self._clock() + retry_after_s
                            assert self._cached is not None
                            return self._cached
                        if attempt < MAX_ATTESTATION_429_RETRIES:
                            await att_resp.aclose()
                            await self._sleep(retry_after_s)
                            attempt += 1
                            continue
                        raise MalibuEHBPError(
                            EHBPErrorCode.ATTESTATION_FAILED,
                            "attestation endpoint returned HTTP 429 (rate limited)",
                        )
                    if att_resp.status_code != 200:
                        raise MalibuEHBPError(
                            EHBPErrorCode.ATTESTATION_FAILED,
                            f"attestation endpoint returned HTTP {att_resp.status_code}",
                        )
                    raw_att = await _read_bounded_async(
                        att_resp, MAX_ATTESTATION_BYTES, EHBPErrorCode.ATTESTATION_FAILED
                    )
                    break
                finally:
                    await att_resp.aclose()
            attestation = _verify_raw_attestation(key_config, raw_att, self._policy)

        now = self._clock()
        self._attestation_retry_not_before = 0.0
        return CachedKeyState(
            key_config=key_config,
            attestation=attestation,
            fetched_at=now,
            expires_at=now + self._ttl_s,
        )
