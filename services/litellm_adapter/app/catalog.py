from __future__ import annotations

import copy
import json
import os
from functools import lru_cache
from pathlib import Path
from typing import Any

PROVIDER_ALIASES = {"claude": "anthropic"}
LITELLM_PREFIXES = {
    "gemini": "gemini",
    "anthropic": "anthropic",
    "openai": "openai",
    "ollama": "ollama_chat",
}
PLATFORM_KEY_ENV = {
    "gemini": "GEMINI_API_KEY",
    "anthropic": "ANTHROPIC_API_KEY",
    "openai": "OPENAI_API_KEY",
}
PLATFORM_MODEL_ENV = {
    "gemini": "GEMINI_MODEL",
    "anthropic": "ANTHROPIC_MODEL",
    "openai": "OPENAI_MODEL",
}
ROUTE_ENV = {
    "prose_draft_v1": "ROUTE_PROSE_DRAFT_MODEL",
    "prose_rewrite_v1": "ROUTE_PROSE_REWRITE_MODEL",
    "next_line_v1": "ROUTE_NEXT_LINE_MODEL",
    "voice_analysis_v1": "ROUTE_VOICE_ANALYSIS_MODEL",
}
# Prices are carried as integer picodollars (1e-12 USD) per token, so the Go
# gateway can bill with integer arithmetic.
PICO_PER_USD = 10**12


class ModelNotSelectable(ValueError):
    """A requested platform model is unknown, not offered, or unpriced."""


@lru_cache(maxsize=1)
def catalog() -> dict[str, Any]:
    path = Path(__file__).with_name("catalog.json")
    data = json.loads(path.read_text(encoding="utf-8"))
    if ollama_enabled():
        data["providers"].append(_ollama_provider())
    return data


def ollama_base_url() -> str:
    return os.getenv("OLLAMA_BASE_URL", "").strip()


def ollama_enabled() -> bool:
    """A local Ollama model, for development only: on when both env vars are set."""
    return bool(ollama_base_url() and os.getenv("OLLAMA_MODEL", "").strip())


def _ollama_provider() -> dict[str, Any]:
    model = os.getenv("OLLAMA_MODEL", "").strip()
    return {
        "id": "ollama",
        "label": "Ollama (local)",
        "description": "A model served by a local Ollama. Development only.",
        "default_model": model,
        "models": [
            {
                "id": model,
                "label": model,
                "tier": "local",
                "capabilities": ["chat", "streaming", "tools"],
                "platform": True,
            }
        ],
    }


@lru_cache(maxsize=1)
def prices() -> dict[str, dict[str, Any]]:
    """The generated snapshot of public model prices (`make refresh-prices`)."""
    path = Path(__file__).with_name("prices.generated.json")
    return json.loads(path.read_text(encoding="utf-8"))["models"]


def canonical_provider(provider: str) -> str:
    normalized = provider.strip().lower()
    return PROVIDER_ALIASES.get(normalized, normalized)


def provider_entry(provider: str) -> dict[str, Any]:
    canonical = canonical_provider(provider)
    for entry in catalog()["providers"]:
        if entry["id"] == canonical:
            return entry
    raise ValueError(f"unsupported provider: {provider}")


def model_entry(provider: str, model: str) -> dict[str, Any]:
    entry = provider_entry(provider)
    for item in entry["models"]:
        if item["id"] == model:
            return item
    raise ValueError(f"unsupported model for {entry['id']}: {model}")


def resolve_model(provider: str, model: str | None) -> tuple[str, str]:
    entry = provider_entry(provider)
    selected = (model or "").strip() or entry["default_model"]
    if selected not in {item["id"] for item in entry["models"]}:
        raise ValueError(f"unsupported model for {entry['id']}: {selected}")
    return entry["id"], selected


def litellm_model(provider: str, model: str | None) -> tuple[str, str, str]:
    canonical, selected = resolve_model(provider, model)
    return canonical, selected, f"{LITELLM_PREFIXES[canonical]}/{selected}"


def pricing(provider: str, model: str) -> dict[str, int] | None:
    if provider == "ollama":
        # Local inference costs the platform nothing.
        return {"input_pico_usd_per_token": 0, "output_pico_usd_per_token": 0}
    entry = prices().get(f"{provider}/{model}")
    if not entry:
        return None
    input_cost = entry.get("input_cost_per_token")
    output_cost = entry.get("output_cost_per_token")
    if input_cost is None or output_cost is None:
        return None
    return {
        "input_pico_usd_per_token": round(float(input_cost) * PICO_PER_USD),
        "output_pico_usd_per_token": round(float(output_cost) * PICO_PER_USD),
    }


def platform_mock() -> bool:
    return os.getenv("LLM_PROVIDER", "").strip().lower() == "mock"


def has_platform_key(provider: str) -> bool:
    if provider == "ollama":
        return ollama_enabled()
    return bool(os.getenv(PLATFORM_KEY_ENV.get(provider, ""), "").strip())


def _split(model_id: str) -> tuple[str, str]:
    if "/" not in model_id:
        raise ValueError(f"model must be provider/model: {model_id}")
    provider, model = model_id.split("/", 1)
    return provider, model


def default_platform_model() -> tuple[str, str]:
    configured = os.getenv("PLATFORM_MODEL", "").strip()
    if "/" in configured:
        return resolve_model(*_split(configured))
    provider = canonical_provider(os.getenv("LLM_PROVIDER", "gemini") or "gemini")
    if provider == "mock":
        provider = "gemini"
    env = PLATFORM_MODEL_ENV.get(provider, "")
    model = os.getenv(env, "").strip() if env else ""
    return resolve_model(provider, model or None)


def route_platform_model(route_alias: str) -> tuple[str, str] | None:
    configured = os.getenv(ROUTE_ENV[route_alias], "").strip()
    if not configured:
        return None
    return resolve_model(*_split(configured))


def platform_model(requested: str = "", route_alias: str = "") -> tuple[str, str]:
    """Resolve the platform model for a request: requested > route > default.

    A requested model must be offered to platform users and priced, or
    ModelNotSelectable is raised. Credentials are checked by the caller.
    """
    if requested:
        try:
            provider, model = resolve_model(*_split(requested))
            offered = model_entry(provider, model).get("platform") is True
        except ValueError:
            raise ModelNotSelectable(requested) from None
        if not offered or pricing(provider, model) is None:
            raise ModelNotSelectable(requested)
        return provider, model
    if route_alias:
        routed = route_platform_model(route_alias)
        if routed:
            return routed
    return default_platform_model()


def priced_platform_model(model_id: str) -> tuple[str, str]:
    """The model the gateway priced its credit hold at, run as named.

    It is not resolved again here: the route or default may have changed since
    the gateway read the catalog, and the run must be the model it billed for.
    It must still be a curated, priced model. Being offered to writers is not
    required, since a route or the default need not be.
    """
    try:
        provider, model = resolve_model(*_split(model_id))
    except ValueError:
        raise ModelNotSelectable(model_id) from None
    if pricing(provider, model) is None:
        raise ModelNotSelectable(model_id)
    return provider, model


def _model_id(resolved: tuple[str, str] | None) -> str | None:
    return f"{resolved[0]}/{resolved[1]}" if resolved else None


def public_catalog() -> dict[str, Any]:
    """The credential-free catalog, with prices, limits and availability."""
    out = copy.deepcopy(catalog())
    mock = platform_mock()
    for provider in out["providers"]:
        for model in provider["models"]:
            price = pricing(provider["id"], model["id"])
            limits = prices().get(f"{provider['id']}/{model['id']}", {})
            offered = model.get("platform") is True
            model["platform"] = offered
            model["pricing"] = price
            model["context_window"] = limits.get("max_input_tokens")
            model["max_output_tokens"] = limits.get("max_output_tokens")
            model["available"] = bool(
                offered and price and (mock or has_platform_key(provider["id"]))
            )
    try:
        default = _model_id(default_platform_model())
    except ValueError:
        default = None
    routes: dict[str, str] = {}
    for alias in ROUTE_ENV:
        try:
            routed = _model_id(route_platform_model(alias))
        except ValueError:
            continue
        if routed:
            routes[alias] = routed
    out["platform"] = {"default": default, "routes": routes, "mock": mock}
    return out
