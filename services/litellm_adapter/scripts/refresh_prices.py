"""Regenerate app/prices.generated.json from LiteLLM's public price map.

Run with `make refresh-prices`. Never edit the output by hand: prices change
only through a reviewed commit of this script's output.
"""

from __future__ import annotations

import json
import sys
import urllib.request
from datetime import date
from pathlib import Path

SOURCE_URL = (
    "https://raw.githubusercontent.com/BerriAI/litellm/main/"
    "model_prices_and_context_window.json"
)
APP_DIR = Path(__file__).resolve().parents[1] / "app"
FIELDS = (
    "input_cost_per_token",
    "output_cost_per_token",
    "max_input_tokens",
    "max_output_tokens",
)


def lookup(source: dict, provider: str, model: str) -> dict | None:
    for key in (f"{provider}/{model}", model):
        entry = source.get(key)
        if isinstance(entry, dict) and entry.get("input_cost_per_token") is not None:
            return entry
    return None


def build(source: dict, catalog: dict) -> tuple[dict, list[str]]:
    models: dict[str, dict] = {}
    missing: list[str] = []
    for provider in catalog["providers"]:
        for model in provider["models"]:
            key = f"{provider['id']}/{model['id']}"
            entry = lookup(source, provider["id"], model["id"])
            if entry is None or entry.get("output_cost_per_token") is None:
                missing.append(key)
                continue
            models[key] = {field: entry.get(field) for field in FIELDS}
    return dict(sorted(models.items())), missing


def main() -> int:
    catalog = json.loads((APP_DIR / "catalog.json").read_text(encoding="utf-8"))
    with urllib.request.urlopen(SOURCE_URL, timeout=30) as response:
        source = json.load(response)
    models, missing = build(source, catalog)
    snapshot = {
        "source": SOURCE_URL,
        "fetched_on": date.today().isoformat(),
        "models": models,
    }
    out = APP_DIR / "prices.generated.json"
    out.write_text(json.dumps(snapshot, indent=2) + "\n", encoding="utf-8")
    print(f"wrote {len(models)} priced models to {out.name}")
    for key in missing:
        # An unpriced model stays in the catalog but platform users can't pick it.
        print(f"warning: no price for {key}", file=sys.stderr)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
