from __future__ import annotations

import datetime
import email.utils
import json
from pathlib import Path
import threading

import httpx
import pytest

from malibu_sdk import (
    ATTESTATION_PATH,
    KEYS_MEDIA_TYPE,
    KEYS_PATH,
    AttestationPolicy,
    EHBPErrorCode,
    MalibuEHBPError,
)
from malibu_sdk.key_manager import (
    DEFAULT_ATTESTATION_RETRY_AFTER_S,
    MAX_ATTESTATION_429_RETRIES,
    MAX_ATTESTATION_RETRY_AFTER_S,
    MAX_ATTESTATION_STALE_S,
    MIN_ATTESTATION_RETRY_AFTER_S,
    AsyncMalibuKeyManager,
    MalibuKeyManager,
    parse_retry_after_s,
)

LIVE_FIXTURE = json.loads(
    (Path(__file__).resolve().parents[2] / "js" / "test" / "fixtures" / "live-proof-fixture.json").read_text("utf-8")
)
OHTTP_KEYS = bytes.fromhex(LIVE_FIXTURE["ohttp_keys_hex"])
VALID_BUNDLE = LIVE_FIXTURE["bundle"]
ATTESTATION_NOW = datetime.datetime.fromisoformat(LIVE_FIXTURE["captured_at"].replace("Z", "+00:00"))


def test_parse_retry_after_s_clamping() -> None:
    wall_now = datetime.datetime(2026, 12, 29, 10, 0, 0, tzinfo=datetime.timezone.utc).timestamp()
    assert parse_retry_after_s(None, wall_now=wall_now) == DEFAULT_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("", wall_now=wall_now) == DEFAULT_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("invalid", wall_now=wall_now) == DEFAULT_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("foo 2099", wall_now=wall_now) == DEFAULT_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("٢", wall_now=wall_now) == DEFAULT_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("12\u00a0", wall_now=wall_now) == DEFAULT_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("-5", wall_now=wall_now) == DEFAULT_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("2.5", wall_now=wall_now) == DEFAULT_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("0", wall_now=wall_now) == MIN_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("12", wall_now=wall_now) == 12.0
    assert parse_retry_after_s("99999", wall_now=wall_now) == MAX_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("9" * 400, wall_now=wall_now) == MAX_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s("Fri, 31 Dec 9999 23:59:59 GMT", wall_now=wall_now) == MAX_ATTESTATION_RETRY_AFTER_S
    future_date = email.utils.format_datetime(
        datetime.datetime.fromtimestamp(wall_now + 15, tz=datetime.timezone.utc), usegmt=True
    )
    far_date = email.utils.format_datetime(
        datetime.datetime.fromtimestamp(wall_now + 500, tz=datetime.timezone.utc), usegmt=True
    )
    past_date = email.utils.format_datetime(
        datetime.datetime.fromtimestamp(wall_now - 10, tz=datetime.timezone.utc), usegmt=True
    )
    assert parse_retry_after_s(future_date, wall_now=wall_now) == pytest.approx(15.0, abs=1.0)
    assert parse_retry_after_s(far_date, wall_now=wall_now) == MAX_ATTESTATION_RETRY_AFTER_S
    assert parse_retry_after_s(past_date, wall_now=wall_now) == MIN_ATTESTATION_RETRY_AFTER_S


def test_sync_key_manager_keeps_cached_key_on_429_and_enforces_stale_grace() -> None:
    clock = [100.0]
    state = {"att_calls": 0, "return_429": False}
    sleeps: list[float] = []

    def handler(req: httpx.Request) -> httpx.Response:
        if req.url.path == KEYS_PATH:
            return httpx.Response(200, content=OHTTP_KEYS, headers={"content-type": KEYS_MEDIA_TYPE})
        if req.url.path == ATTESTATION_PATH:
            state["att_calls"] += 1
            if state["return_429"]:
                return httpx.Response(429, json={"error": {"code": "rate_limited"}}, headers={"retry-after": "15"})
            return httpx.Response(200, json=VALID_BUNDLE)
        raise AssertionError(f"unexpected URL {req.url}")

    km = MalibuKeyManager(
        base_url="https://sg.api.malibu.tech",
        key_ttl_s=10.0,
        attestation_policy=AttestationPolicy(now=ATTESTATION_NOW),
        transport=httpx.MockTransport(handler),
        clock=lambda: clock[0],
        sleep=sleeps.append,
    )
    first = km.get_key()
    assert first.attestation is not None and first.attestation.valid
    assert state["att_calls"] == 1

    clock[0] += 11.0
    state["return_429"] = True
    fallback = km.get_key()
    assert fallback is first
    assert state["att_calls"] == 2
    assert sleeps == []

    clock[0] += 10.0
    assert km.get_key() is first
    assert state["att_calls"] == 2

    # Past MAX_ATTESTATION_STALE_S, cached fallback must fail closed after bounded retries.
    clock[0] = first.expires_at + MAX_ATTESTATION_STALE_S + 1.0
    with pytest.raises(MalibuEHBPError) as exc_info:
        km.get_key()
    assert exc_info.value.code == EHBPErrorCode.ATTESTATION_FAILED
    assert sleeps

    # After failure cooldown expires and server recovers, refresh succeeds.
    clock[0] += 20.0
    state["return_429"] = False
    refreshed = km.get_key()
    assert refreshed is not first
    assert refreshed.attestation is not None and refreshed.attestation.valid


def test_sync_key_manager_cold_start_429_retries_budget_and_errors() -> None:
    state = {"att_calls": 0, "fail_count": 2, "ra_seq": ["99999", "bogus"]}
    sleeps: list[float] = []

    def handler(req: httpx.Request) -> httpx.Response:
        if req.url.path == KEYS_PATH:
            return httpx.Response(200, content=OHTTP_KEYS, headers={"content-type": KEYS_MEDIA_TYPE})
        if req.url.path == ATTESTATION_PATH:
            state["att_calls"] += 1
            if state["att_calls"] <= state["fail_count"]:
                idx = min(state["att_calls"] - 1, len(state["ra_seq"]) - 1)
                return httpx.Response(429, headers={"retry-after": state["ra_seq"][idx]})
            return httpx.Response(200, json=VALID_BUNDLE)
        raise AssertionError(f"unexpected URL {req.url}")

    km = MalibuKeyManager(
        base_url="https://sg.api.malibu.tech",
        attestation_policy=AttestationPolicy(now=ATTESTATION_NOW),
        transport=httpx.MockTransport(handler),
        sleep=sleeps.append,
    )
    got = km.get_key()
    assert got.attestation is not None and got.attestation.valid
    assert state["att_calls"] == 3
    assert sleeps == [MAX_ATTESTATION_RETRY_AFTER_S, DEFAULT_ATTESTATION_RETRY_AFTER_S]

    # [60s, 60s] stops after 1 sleep because 120s > 90s total sleep budget.
    km.invalidate()
    state["att_calls"] = 0
    state["fail_count"] = 10
    state["ra_seq"] = ["60", "60"]
    sleeps.clear()
    with pytest.raises(MalibuEHBPError) as exc_info:
        km.get_key()
    assert exc_info.value.code == EHBPErrorCode.ATTESTATION_FAILED
    assert sleeps == [60.0]
    assert state["att_calls"] == MAX_ATTESTATION_429_RETRIES


async def test_async_key_manager_429_cached_stale_force_and_cooldown() -> None:
    clock = [200.0]
    state = {"att_calls": 0, "fail_count": 2, "return_429": False}
    sleeps: list[float] = []

    async def fake_sleep(s: float) -> None:
        sleeps.append(s)

    def handler(req: httpx.Request) -> httpx.Response:
        if req.url.path == KEYS_PATH:
            return httpx.Response(200, content=OHTTP_KEYS, headers={"content-type": KEYS_MEDIA_TYPE})
        if req.url.path == ATTESTATION_PATH:
            state["att_calls"] += 1
            if state["return_429"] or state["att_calls"] <= state["fail_count"]:
                ra = "99999" if state["att_calls"] == 1 else "15"
                return httpx.Response(429, headers={"retry-after": ra})
            return httpx.Response(200, json=VALID_BUNDLE)
        raise AssertionError(f"unexpected URL {req.url}")

    km = AsyncMalibuKeyManager(
        base_url="https://sg.api.malibu.tech",
        key_ttl_s=10.0,
        attestation_policy=AttestationPolicy(now=ATTESTATION_NOW),
        transport=httpx.MockTransport(handler),
        clock=lambda: clock[0],
        sleep=fake_sleep,
    )
    first = await km.get_key()
    assert first.attestation is not None and first.attestation.valid
    assert state["att_calls"] == 3
    assert sleeps == [MAX_ATTESTATION_RETRY_AFTER_S, 15.0]

    clock[0] += 11.0
    state["return_429"] = True
    sleeps.clear()
    fallback = await km.get_key()
    assert fallback is first
    assert state["att_calls"] == 4
    assert sleeps == []

    # force_refresh=True must NOT silently fall back to cached key on 429 and sets cooldown.
    with pytest.raises(MalibuEHBPError) as exc_info:
        await km.get_key(force_refresh=True)
    assert exc_info.value.code == EHBPErrorCode.ATTESTATION_FAILED
    calls_after = state["att_calls"]
    with pytest.raises(MalibuEHBPError):
        await km.refresh_stale_key(first.key_config.fingerprint)
    assert state["att_calls"] == calls_after


def test_sync_refresh_stale_key_force_refresh_cooldown_and_non_blocking_sleep() -> None:
    clock = [100.0]
    state = {"att_calls": 0, "keys_calls": 0, "mode": "ok"}
    sleeps: list[float] = []

    def handler(req: httpx.Request) -> httpx.Response:
        if req.url.path == KEYS_PATH:
            state["keys_calls"] += 1
            return httpx.Response(200, content=OHTTP_KEYS, headers={"content-type": KEYS_MEDIA_TYPE})
        if req.url.path == ATTESTATION_PATH:
            state["att_calls"] += 1
            if state["mode"] == "429_always" or (state["mode"] == "429_once" and state["att_calls"] == 2):
                return httpx.Response(429, headers={"retry-after": "10"})
            return httpx.Response(200, json=VALID_BUNDLE)
        raise AssertionError(f"unexpected URL {req.url}")

    km = MalibuKeyManager(
        base_url="https://sg.api.malibu.tech",
        key_ttl_s=10.0,
        attestation_policy=AttestationPolicy(now=ATTESTATION_NOW),
        transport=httpx.MockTransport(handler),
        clock=lambda: clock[0],
        sleep=sleeps.append,
    )
    first = km.get_key()
    state["mode"] = "429_once"
    refreshed = km.refresh_stale_key(first.key_config.fingerprint)
    assert refreshed is not first
    assert sleeps == [10.0]
    assert state["keys_calls"] >= 3

    # Persistent 429 on refresh_stale_key throws and arms failure cooldown.
    state["mode"] = "429_always"
    with pytest.raises(MalibuEHBPError) as exc_info:
        km.refresh_stale_key(refreshed.key_config.fingerprint)
    assert exc_info.value.code == EHBPErrorCode.ATTESTATION_FAILED
    calls_before = state["att_calls"]
    with pytest.raises(MalibuEHBPError):
        km.refresh_stale_key(refreshed.key_config.fingerprint)
    assert state["att_calls"] == calls_before

    # Explicit force_refresh=True also fails fast during cooldown.
    with pytest.raises(MalibuEHBPError):
        km.get_key(force_refresh=True)
    assert state["att_calls"] == calls_before

    # Verify get_cached() and invalidate() never block while another thread sleeps.
    entered = threading.Event()
    wake = threading.Event()
    call_n = {"n": 0}

    def slow_handler(req: httpx.Request) -> httpx.Response:
        if req.url.path == KEYS_PATH:
            return httpx.Response(200, content=OHTTP_KEYS, headers={"content-type": KEYS_MEDIA_TYPE})
        call_n["n"] += 1
        if call_n["n"] == 1:
            return httpx.Response(429, headers={"retry-after": "2"})
        return httpx.Response(200, json=VALID_BUNDLE)

    def blocking_sleep(_: float) -> None:
        entered.set()
        wake.wait(timeout=5.0)

    racing = MalibuKeyManager(
        base_url="https://sg.api.malibu.tech",
        attestation_policy=AttestationPolicy(now=ATTESTATION_NOW),
        transport=httpx.MockTransport(slow_handler),
        sleep=blocking_sleep,
    )
    t = threading.Thread(target=racing.get_key)
    t.start()
    assert entered.wait(timeout=2.0)
    assert racing.get_cached() is None
    racing.invalidate()
    wake.set()
    t.join(timeout=2.0)
    assert not t.is_alive()
    assert racing.get_cached() is None
