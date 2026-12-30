from __future__ import annotations

import asyncio
import importlib.util
import json
import os
import subprocess
import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

from app import catalog as catalog_module
from app import main as main_module
from app import provider as provider_module
from app.catalog import litellm_model
from app.main import app
from app.mock import mock_events
from app.contracts import ChatRequest
from app.provider import AdapterError, estimated_usage, request_identity


_SCRIPT = Path(__file__).resolve().parents[1] / "scripts/refresh_prices.py"
_spec = importlib.util.spec_from_file_location("refresh_prices", _SCRIPT)
refresh_prices = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(refresh_prices)


@pytest.fixture(autouse=True)
def allow_force_mock(monkeypatch):
    monkeypatch.setenv("ALLOW_FORCE_MOCK", "true")


def request_payload(**overrides):
    payload = {
        "version": 1,
        "user_id": "user-1",
        "messages": [{"role": "user", "parts": [{"type": "text", "text": "Hello"}]}],
        "max_output_tokens": 64,
        "force_mock": True,
    }
    payload.update(overrides)
    return payload


def test_catalog_resolves_legacy_anthropic_alias():
    assert litellm_model("claude", None) == (
        "anthropic",
        "claude-haiku-4-5-20251001",
        "anthropic/claude-haiku-4-5-20251001",
    )


def test_catalog_rejects_models_outside_curated_allowlist():
    with pytest.raises(ValueError):
        litellm_model("openai", "made-up-model")


def test_platform_route_is_configured_and_byok_takes_precedence(monkeypatch):
    monkeypatch.setenv("PLATFORM_MODEL", "gemini/gemini-2.5-flash")
    monkeypatch.setenv("ROUTE_NEXT_LINE_MODEL", "gemini/gemini-2.5-flash-lite")
    monkeypatch.setenv("GEMINI_API_KEY", "test-platform-key")
    request = ChatRequest.model_validate(request_payload(route_alias="next_line_v1"))
    assert request_identity(request)[:2] == ("gemini", "gemini-2.5-flash-lite")
    byok = request.model_copy(update={"byok_provider": "anthropic", "byok_api_key": "writer-key", "byok_model": "claude-sonnet-4-6"})
    assert request_identity(byok)[:2] == ("anthropic", "claude-sonnet-4-6")
    monkeypatch.setenv("ROUTE_NEXT_LINE_MODEL", "not-a-provider-model")
    with pytest.raises(AdapterError):
        request_identity(request)
    assert request_identity(byok)[:2] == ("anthropic", "claude-sonnet-4-6")


def test_catalog_endpoint_requires_internal_token(monkeypatch):
    monkeypatch.setenv("INTERNAL_SERVICE_TOKEN", "secret")
    client = TestClient(app)
    assert client.get("/v1/providers").status_code == 401
    response = client.get("/v1/providers", headers={"X-Internal-Token": "secret"})
    assert response.status_code == 200
    assert {item["id"] for item in response.json()["providers"]} == {
        "gemini",
        "anthropic",
        "openai",
    }


def test_buffered_mock_replays_shared_contract_fixture(monkeypatch):
    monkeypatch.delenv("INTERNAL_SERVICE_TOKEN", raising=False)
    response = TestClient(app).post("/v1/chat", json=request_payload(stream=False))
    assert response.status_code == 200
    body = response.json()
    assert body["provider"] == "gemini"
    assert body["usage"]["total_tokens"] > 0
    assert "lighthouse" in body["parts"][0]["text"].lower()


@pytest.mark.asyncio
async def test_scripted_tool_round_uses_existing_fixture():
    request = ChatRequest.model_validate(
        request_payload(
            messages=[
                {
                    "role": "user",
                    "parts": [{"type": "text", "text": "Please revise. __script: tool-then-answer"}],
                }
            ]
        )
    )
    events = [event async for event in mock_events(request)]
    assert any(event["type"] == "tool_call_delta" for event in events)
    assert events[-1]["finish_reason"] == "tool_calls"


def test_generate_mock_uses_nonzero_estimated_usage(monkeypatch):
    monkeypatch.setenv("LLM_PROVIDER", "mock")
    response = TestClient(app).post(
        "/v1/generate", json={"user_id": "user-1", "prompt": "Write a line"}
    )
    assert response.status_code == 200
    assert response.json()["usage"]["total_tokens"] > 0


def test_token_estimate_never_reports_zero():
    usage = estimated_usage("", "")
    assert usage.prompt_tokens == 1
    assert usage.completion_tokens == 1


@pytest.mark.asyncio
async def test_stream_preflight_maps_provider_error_before_sse(monkeypatch):
    async def fail(*_args, **_kwargs):
        raise AdapterError(401, "provider_auth")

    monkeypatch.setattr("app.main.completion", fail)
    monkeypatch.setenv("LLM_PROVIDER", "gemini")
    response = TestClient(app).post(
        "/v1/chat",
        json=request_payload(
            stream=True,
            force_mock=False,
            byok_provider="gemini",
            byok_api_key="invalid",
            byok_model="gemini-2.5-flash",
        ),
    )
    assert response.status_code == 401
    assert json.loads(response.text)["detail"] == "provider_auth"


def _clear_platform_env(monkeypatch):
    for name in (
        "PLATFORM_MODEL",
        "GEMINI_MODEL",
        "GEMINI_API_KEY",
        "ANTHROPIC_API_KEY",
        "OPENAI_API_KEY",
        "ROUTE_NEXT_LINE_MODEL",
    ):
        monkeypatch.delenv(name, raising=False)


def test_requested_model_beats_route_and_default(monkeypatch):
    _clear_platform_env(monkeypatch)
    monkeypatch.setenv("LLM_PROVIDER", "gemini")
    monkeypatch.setenv("PLATFORM_MODEL", "gemini/gemini-2.5-flash")
    monkeypatch.setenv("ROUTE_NEXT_LINE_MODEL", "gemini/gemini-2.5-flash-lite")
    monkeypatch.setenv("GEMINI_API_KEY", "platform-key")
    request = ChatRequest.model_validate(
        request_payload(route_alias="next_line_v1", model="gemini/gemini-3.5-flash-lite")
    )
    assert request_identity(request)[:2] == ("gemini", "gemini-3.5-flash-lite")
    byok = request.model_copy(
        update={"byok_provider": "openai", "byok_api_key": "writer-key", "byok_model": "gpt-4o"}
    )
    assert request_identity(byok)[:2] == ("openai", "gpt-4o")


@pytest.mark.parametrize(
    "requested",
    ["openai/made-up-model", "gemini-2.5-pro", "mistral/large", "anthropic/claude-sonnet-4-6"],
)
def test_requested_model_refused_when_unknown_malformed_or_unkeyed(monkeypatch, requested):
    _clear_platform_env(monkeypatch)
    monkeypatch.setenv("LLM_PROVIDER", "gemini")
    monkeypatch.setenv("GEMINI_API_KEY", "platform-key")
    request = ChatRequest.model_validate(request_payload(model=requested))
    with pytest.raises(AdapterError) as raised:
        request_identity(request)
    assert raised.value.status_code == 400
    assert raised.value.code == "model_not_available"


def test_priced_model_runs_even_when_the_route_has_moved(monkeypatch):
    # The gateway priced its hold from a cached catalog naming 2.5-flash-lite;
    # this adapter's route now says 2.5-pro. The run must match the hold.
    _clear_platform_env(monkeypatch)
    monkeypatch.setenv("LLM_PROVIDER", "gemini")
    monkeypatch.setenv("PLATFORM_MODEL", "gemini/gemini-3.5-flash-lite")
    monkeypatch.setenv("ROUTE_NEXT_LINE_MODEL", "gemini/gemini-2.5-pro")
    monkeypatch.setenv("GEMINI_API_KEY", "platform-key")
    request = ChatRequest.model_validate(
        request_payload(route_alias="next_line_v1", priced_model="gemini/gemini-2.5-flash-lite")
    )
    assert request_identity(request)[:2] == ("gemini", "gemini-2.5-flash-lite")
    default = ChatRequest.model_validate(request_payload(priced_model="gemini/gemini-2.5-flash-lite"))
    assert request_identity(default)[:2] == ("gemini", "gemini-2.5-flash-lite")


def test_priced_model_need_not_be_offered_to_writers(monkeypatch):
    _clear_platform_env(monkeypatch)
    monkeypatch.setenv("GEMINI_API_KEY", "platform-key")
    entry = catalog_module.model_entry("gemini", "gemini-2.5-pro")
    monkeypatch.setitem(entry, "platform", False)
    request = ChatRequest.model_validate(request_payload(priced_model="gemini/gemini-2.5-pro"))
    assert request_identity(request)[:2] == ("gemini", "gemini-2.5-pro")


@pytest.mark.parametrize(
    "priced", ["openai/made-up-model", "gemini-2.5-pro", "anthropic/claude-sonnet-4-6"]
)
def test_priced_model_this_adapter_cannot_run_is_refused_not_swapped(monkeypatch, priced):
    _clear_platform_env(monkeypatch)
    monkeypatch.setenv("LLM_PROVIDER", "gemini")
    monkeypatch.setenv("GEMINI_API_KEY", "platform-key")
    request = ChatRequest.model_validate(
        request_payload(route_alias="next_line_v1", priced_model=priced)
    )
    with pytest.raises(AdapterError) as raised:
        request_identity(request)
    assert (raised.value.status_code, raised.value.code) == (503, "provider_unavailable")


def test_requested_model_refused_when_not_offered_to_platform(monkeypatch):
    _clear_platform_env(monkeypatch)
    monkeypatch.setenv("GEMINI_API_KEY", "platform-key")
    entry = catalog_module.model_entry("gemini", "gemini-2.5-pro")
    monkeypatch.setitem(entry, "platform", False)
    with pytest.raises(catalog_module.ModelNotSelectable):
        catalog_module.platform_model("gemini/gemini-2.5-pro")


def test_unpriced_model_is_not_selectable(monkeypatch):
    _clear_platform_env(monkeypatch)
    monkeypatch.setenv("GEMINI_API_KEY", "platform-key")
    monkeypatch.delitem(catalog_module.prices(), "gemini/gemini-2.5-pro")
    with pytest.raises(catalog_module.ModelNotSelectable):
        catalog_module.platform_model("gemini/gemini-2.5-pro")


def test_public_catalog_reports_prices_availability_and_platform(monkeypatch):
    _clear_platform_env(monkeypatch)
    monkeypatch.setenv("LLM_PROVIDER", "gemini")
    monkeypatch.setenv("GEMINI_MODEL", "gemini-3.5-flash-lite")
    monkeypatch.setenv("GEMINI_API_KEY", "platform-key")
    monkeypatch.setenv("ROUTE_NEXT_LINE_MODEL", "gemini/gemini-2.5-flash-lite")
    out = catalog_module.public_catalog()
    models = {
        f"{p['id']}/{m['id']}": m for p in out["providers"] for m in p["models"]
    }
    lite = models["gemini/gemini-2.5-flash-lite"]
    assert lite["pricing"] == {
        "input_pico_usd_per_token": 100_000,
        "output_pico_usd_per_token": 400_000,
    }
    # Priced and keyed, but not offered to platform users: BYOK only.
    assert lite["platform"] is False and lite["available"] is False
    offered = models["gemini/gemini-3.5-flash-lite"]
    assert offered["available"] is True and offered["context_window"] > 0
    # Anthropic has no platform key here, so it is listed but not available.
    assert models["anthropic/claude-sonnet-4-6"]["available"] is False
    assert out["platform"] == {
        "default": "gemini/gemini-3.5-flash-lite",
        "routes": {"next_line_v1": "gemini/gemini-2.5-flash-lite"},
        "mock": False,
    }
    # The cached catalog itself is never mutated.
    assert "pricing" not in catalog_module.catalog()["providers"][0]["models"][0]


def test_mock_mode_makes_every_priced_platform_model_available(monkeypatch):
    _clear_platform_env(monkeypatch)
    monkeypatch.setenv("LLM_PROVIDER", "mock")
    out = catalog_module.public_catalog()
    models = [m for p in out["providers"] for m in p["models"]]
    assert all(m["available"] for m in models if m["platform"])
    assert not any(m["available"] for m in models if not m["platform"])
    assert out["platform"]["mock"] is True
    assert out["platform"]["default"].startswith("gemini/")


@pytest.mark.asyncio
async def test_mock_echoes_requested_platform_model():
    request = ChatRequest.model_validate(request_payload(model="anthropic/claude-opus-4-7"))
    events = [event async for event in mock_events(request)]
    reported = {(e.get("provider"), e.get("model")) for e in events if e.get("model")}
    assert reported == {("anthropic", "claude-opus-4-7")}


def test_price_snapshot_covers_catalog_and_is_sorted():
    snapshot = json.loads(
        (Path(catalog_module.__file__).with_name("prices.generated.json")).read_text()
    )
    keys = list(snapshot["models"])
    assert keys == sorted(keys)
    catalog_keys = {
        f"{p['id']}/{m['id']}" for p in catalog_module.catalog()["providers"] for m in p["models"]
    }
    assert set(keys) <= catalog_keys


def test_refresh_script_keeps_only_catalog_models_and_reports_missing():
    source = {
        "gemini/gemini-2.5-pro": {"input_cost_per_token": 1e-6, "output_cost_per_token": 2e-6},
        "gpt-4o": {"input_cost_per_token": 3e-6, "output_cost_per_token": 4e-6},
        "some-other-model": {"input_cost_per_token": 9, "output_cost_per_token": 9},
    }
    catalog = {
        "providers": [
            {"id": "gemini", "models": [{"id": "gemini-2.5-pro"}, {"id": "gemini-x"}]},
            {"id": "openai", "models": [{"id": "gpt-4o"}]},
        ]
    }
    models, missing = refresh_prices.build(source, catalog)
    assert list(models) == ["gemini/gemini-2.5-pro", "openai/gpt-4o"]
    assert missing == ["gemini/gemini-x"]


def test_thought_signature_moves_out_of_the_tool_call_id():
    from app.provider import _provider_meta, _split_tool_call_id

    packed = "call_123__thought__" + "A" * 600 + "="
    call_id, signature = _split_tool_call_id(packed)
    assert call_id == "call_123"
    assert signature == "A" * 600 + "="
    assert _provider_meta({}, signature) == {"thought_signature": signature}
    assert _split_tool_call_id("call_9") == ("call_9", None)
    assert _provider_meta({"thoughtSignature": "s"}) == {"thought_signature": "s"}
    assert _provider_meta({}) is None


def test_the_signature_goes_back_where_litellm_reads_it():
    from app.contracts import ChatMessage
    from app.provider import _message

    message = ChatMessage.model_validate(
        {
            "role": "assistant",
            "parts": [
                {
                    "type": "tool_call",
                    "tool_call_id": "call_123",
                    "name": "get_story_overview",
                    "arguments": {},
                    "provider_meta": {"thought_signature": "sig"},
                }
            ],
        }
    )
    call = _message(message)["tool_calls"][0]
    assert call["id"] == "call_123"
    assert call["provider_specific_fields"] == {"thought_signature": "sig"}


def test_platform_offers_only_gemini_flash_lite():
    """Platform credits pay for one cheap model. Every other model needs the
    writer's own key; offering another is a cost decision, not a catalog edit."""
    offered = [
        f"{p['id']}/{m['id']}"
        for p in catalog_module.catalog()["providers"]
        for m in p["models"]
        if m.get("platform") is True
    ]
    assert offered == ["gemini/gemini-3.5-flash-lite"]


@pytest.fixture
def slow_provider(monkeypatch):
    """A provider that never answers, recording whether its call was cancelled."""
    calls = []

    async def acompletion(**_params):
        calls.append("started")
        try:
            await asyncio.Event().wait()
        except asyncio.CancelledError:
            calls.append("cancelled")
            raise

    monkeypatch.setenv("LLM_PROVIDER", "gemini")
    monkeypatch.setenv("GEMINI_API_KEY", "test-platform-key")
    monkeypatch.setattr(provider_module.litellm, "acompletion", acompletion)
    return calls


PROVIDER_ROUTES = [
    ("/v1/generate", {"prompt": "Hello", "max_output_tokens": 64}),
    ("/v1/chat", request_payload(force_mock=False, stream=False)),
    ("/v1/chat", request_payload(force_mock=False, stream=True)),
]


@pytest.mark.parametrize(("path", "body"), PROVIDER_ROUTES)
def test_slow_provider_is_cancelled_and_reported_as_timeout(monkeypatch, slow_provider, path, body):
    monkeypatch.setattr(provider_module, "PROVIDER_TIMEOUT_SECONDS", 0.05)
    monkeypatch.setattr(main_module, "PROVIDER_TIMEOUT_SECONDS", 0.05)
    response = TestClient(app).post(path, json=body)
    assert (response.status_code, response.json()["detail"]) == (504, "provider_timeout")
    assert slow_provider == ["started", "cancelled"]


@pytest.mark.parametrize(("path", "body"), PROVIDER_ROUTES)
async def test_client_hangup_cancels_the_provider_call(slow_provider, path, body):
    sent_body = False

    async def receive():
        nonlocal sent_body
        if not sent_body:
            sent_body = True
            return {"type": "http.request", "body": json.dumps(body).encode(), "more_body": False}
        while not slow_provider:
            await asyncio.sleep(0)
        return {"type": "http.disconnect"}

    async def send(_message):
        pass

    scope = {
        "type": "http", "asgi": {"version": "3.0"}, "http_version": "1.1", "method": "POST",
        "scheme": "http", "path": path, "raw_path": path.encode(), "query_string": b"",
        "headers": [(b"content-type", b"application/json")], "client": ("test", 1), "server": ("test", 80),
    }
    await asyncio.wait_for(app(scope, receive, send), timeout=5)
    assert slow_provider == ["started", "cancelled"]


@pytest.mark.parametrize(
    ("path", "body"),
    [("/v1/generate", {"prompt": "Hello", "force_mock": True}), ("/v1/chat", request_payload())],
)
def test_force_mock_is_refused_unless_enabled(monkeypatch, path, body):
    monkeypatch.delenv("ALLOW_FORCE_MOCK")
    response = TestClient(app).post(path, json=body)
    assert (response.status_code, response.json()["detail"]) == (400, "force_mock_disabled")


def test_allow_force_mock_stops_startup_on_cloud_run():
    env = {**os.environ, "ALLOW_FORCE_MOCK": "true", "K_SERVICE": "credit-proxy-llmproxy"}
    result = subprocess.run(
        [sys.executable, "-c", "import app.main"], env=env, capture_output=True, text=True,
        cwd=Path(__file__).resolve().parents[1],
    )
    assert result.returncode != 0
    assert "ALLOW_FORCE_MOCK must not be set on Cloud Run" in result.stderr
