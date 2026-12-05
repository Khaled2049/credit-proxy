# creditProxy API Documentation

Three Go services and one private Python/LiteLLM adapter sit behind the **gateway**.
The other services are internal and are only reachable on the Docker Compose network.

| Service  | Port | Role | Backing store | OpenAPI spec |
|----------|------|------|---------------|--------------|
| gateway  | 8080 | Public API: auth, rate limiting, credit orchestration | — | [`openapi/gateway.yaml`](openapi/gateway.yaml) |
| usage    | 8081 | Credit balances, reservations, platform daily cap | Redis 7 | [`openapi/usage.yaml`](openapi/usage.yaml) |
| llmproxy | 8082 | LiteLLM adapter for Gemini/OpenAI/Anthropic/mock | Provider APIs | [`openapi/llmproxy.yaml`](openapi/llmproxy.yaml) |
| ledger   | 8083 | Append-only audit log of every credit event | Postgres 16 | [`openapi/ledger.yaml`](openapi/ledger.yaml) |

Import any of the YAML files in [`docs/openapi/`](openapi/) into Postman (*Import → File*) or Insomnia (*Create → Import*). Each spec carries its own `localhost` server URL, so requests work out of the box against `make docker-up`.

---

## Gateway (`:8080`) — public entry point

The only service clients should talk to. It authenticates the caller (`pkg/auth` — OIDC + Firebase depending on `AUTH_MODE`), enforces per-user rate limits (`MAX_REQUESTS_PER_MINUTE_PER_USER`), estimates token cost, and orchestrates the reserve → generate → commit flow across the other three services.

### `POST /v1/generate`

The main endpoint. Two paths:

**Platform-credits path (default):**
1. Validate prompt (`MAX_PROMPT_CHARS`) and `max_output_tokens` (`MAX_OUTPUT_TOKENS`).
2. Resolve the model (`route_alias`, else the platform default) and its price from llmproxy's catalog, then estimate credits: `(prompt tokens × input price + max_output_tokens × output price) / CREDIT_MICRO_USD`. An unpriced model is refused with 503 `pricing_unavailable`.
3. Reserve credits in **usage** (checks the platform daily cap first, then the user balance).
4. Call **llmproxy** with the `X-Internal-Token` shared secret, naming the model priced in step 2 as `priced_model`. llmproxy runs that model rather than resolving the route or default itself, so the model run is the model billed even if its configuration changed since the gateway read the catalog.
5. On success, commit the reservation with the provider's *actual* token usage (over/under-spend is reconciled). On LLM failure, release the reservation.
6. Every step emits an event to **ledger** (`credits_reserved`, `credits_committed`, `credits_released`, `commit_failed`).

**BYOK path** (`byok_provider` + `byok_api_key` present): skips credit reservation entirely; the LiteLLM adapter uses the caller's key only for that request. Only a `byok_generate` audit event is written.

Request body:

```json
{
  "user_id": "user_123",
  "prompt": "Explain Redis Lua scripts",
  "max_output_tokens": 512,
  "temperature": 0.7,
  "force_mock": false,
  "idempotency_key": "optional — also read from Idempotency-Key header, else generated",
  "feature": "optional usage tag, e.g. next_line — unknown values are recorded as other",
  "byok_provider": "gemini | openai | anthropic | claude (optional)",
  "byok_api_key": "sk-... (optional)",
  "byok_model": "optional model override"
}
```

Response `200`:

```json
{
  "reservation_id": "res_…",
  "idempotency_key": "idem_…",
  "estimated_credits": 8,
  "actual_credits": 3,
  "byok": false,
  "response": {
    "output": "…generated text…",
    "model": "gemini-2.5-flash-lite",
    "usage": { "prompt_tokens": 12, "completion_tokens": 230, "total_tokens": 242 }
  }
}
```

Errors: `400` (missing prompt, prompt too long, `max_output_tokens` over cap), `401`/`403` (auth), `402` (insufficient credits), `409` (commit failed), `429` (per-user rate limit or platform daily cap), `502`/`503` (upstream failures). Error bodies are generic and include a `ref req_…` correlation ID that maps to the server logs.

### `GET /v1/users/{userId}/balance`

Proxies to usage. The `userId` is cross-checked against the caller's authenticated identity.

### `POST /v1/credits/purchase`

Proxies `{ "user_id", "credits" }` to usage. Returns `503` if the usage purchase API is disabled (`ENABLE_PURCHASE_API=false`), `429` when the per-user daily purchase cap is hit.

### `GET /health`

`{ "status": "ok", "version": …, "commit": … }`

---

## Usage (`:8081`) — credit accounting (Redis)

Owns all credit state. Every mutation is a Redis Lua script, so reserve/commit/release are atomic even under concurrent requests. New users are lazily granted `INITIAL_CREDITS` (atomic `SetNX`) on first contact from any endpoint.

Redis keys:
- `user:credits:<userID>` — integer balance
- `reservation:<reservationID>` — hash: `user_id`, `amount`, `status` (`reserved` → `committed`/`released`)
- `platform:daily:<YYYY-MM-DD>` — count of non-BYOK requests today (25 h TTL)
- `user:purchases:<userID>:<YYYY-MM-DD>` — per-user purchase count today

### `POST /v1/reservations`

Places a hold on the user's credits. First increments the platform daily counter and rejects with `429` if `PLATFORM_DAILY_REQUEST_LIMIT` is reached; then decrements the balance or returns `402 insufficient credits`. Body: `{ "reservation_id"?, "user_id", "estimated_credits", "ttl_seconds"? }` (TTL defaults to 120 s; the gateway sends 180 s).

### `POST /v1/reservations/{reservationId}/commit?user_id={userId}`

Finalizes a hold with the real cost: `{ "actual_credits": 3 }`. The Lua script refunds over-reservation or charges the difference for under-reservation (`402` if the balance can't cover it). `409` if the reservation is missing/expired or already released. Committing twice is a no-op success.

### `POST /v1/reservations/{reservationId}/release?user_id={userId}`

Cancels a hold and refunds the full reserved amount. Body: `{ "reason": "llm_failure" }` (optional). `409` if already committed.

### `GET /v1/users/{userId}/balance`

Returns `{ "user_id", "available_credits", "effective_credits" }`. Materializes the initial-credit grant for brand-new users.

### `POST /v1/credits/purchase`

Gated by `ENABLE_PURCHASE_API` (returns `404` when disabled). Enforces `MAX_PURCHASES_PER_DAY_PER_USER` (`429` when exceeded), then atomically adds credits. Returns `{ "user_id", "purchased_credits", "available_credits" }`.

---

## LLM Proxy (`:8082`) — provider adapter

The only service that talks to actual LLM APIs. It is implemented in Python under
`services/litellm_adapter` and uses a pinned LiteLLM release. The platform provider
is chosen at startup (`LLM_PROVIDER`: `gemini`, `openai`, `anthropic`, `mock`) and
can be overridden per request:

- `force_mock: true` → mock provider
- `byok_provider` + `byok_api_key` → request-scoped provider credentials (`gemini`, `openai`, `anthropic`/legacy `claude`)

`route_alias` is an optional task route on both generate and chat requests. The
gateway accepts only `prose_draft_v1`, `prose_rewrite_v1`, `next_line_v1`, and
`voice_analysis_v1`; unknown values return `400` before a reservation. The
adapter maps these to `ROUTE_PROSE_DRAFT_MODEL`, `ROUTE_PROSE_REWRITE_MODEL`,
`ROUTE_NEXT_LINE_MODEL`, and `ROUTE_VOICE_ANALYSIS_MODEL`, respectively. Each
value uses the curated `provider/model` form; an unset task route falls back
to `PLATFORM_MODEL` and then the existing provider default. BYOK always uses
the writer's selected provider and model, regardless of alias. The `feature`
field remains a usage label and does not select a model.

The adapter also exposes `GET /v1/providers` for the curated catalog and
`POST /v1/providers/validate` for a one-token key/model validation. Both require
the internal service token; the gateway exposes corresponding authenticated routes.

### `POST /v1/generate`

Requires `X-Internal-Token` header when `INTERNAL_SERVICE_TOKEN` is configured (`401` otherwise). Same `GenerateRequest` body as the gateway. Returns the raw `GenerateResponse` (`output`, `model`, `usage`). When the provider reports real token usage it is passed through; otherwise usage is estimated heuristically (~1.3 tokens/word). Provider failures return a generic message with an `llm_…` correlation ref; the upstream status code is classified and forwarded so callers can distinguish bad API keys from provider outages.

### `GET /health`

Includes the active provider: `{ "status": "ok", "provider": "mock", … }`

---

## Admin routes (gateway)

`GET /v1/admin/usage/daily`, `/v1/admin/usage/users`, `/v1/admin/usage/users/{userId}`, `/v1/admin/platform/today` and `/v1/admin/users/{userId}/balance` proxy to the ledger and usage services, forwarding only their documented query parameters. Each requires the normal caller check (OIDC in production) **and** a forwarded `X-Firebase-Token` verified with the revocation check and carrying `admin: true` (`401`/`403` otherwise; `dev` mode skips both, as for every route). Responses are aggregates only, with `Cache-Control: no-store`. `/v1/admin/platform/today` returns `{day, requests, requestLimit, credits, creditLimit, resetsAt}` from the two platform Redis counters. `/v1/admin/users/{userId}/balance` returns `{userId, hasBalance, availableCredits}` and, unlike the user-facing balance route, never grants `INITIAL_CREDITS`: an admin looking must not change the account.

## Ledger (`:8083`) — audit trail (Postgres)

Append-only record of every credit event. Never affects balances — it's the reconciliation/audit source of truth. Schema is auto-applied at startup.

### `POST /v1/events`

Body: `{ "idempotency_key", "user_id", "reservation_id"?, "event_type", "credits", "payload"? }`. Idempotent: replaying the same `idempotency_key` is a no-op upsert that returns the original row. Event types emitted by the gateway: `credits_reserved`, `credits_committed`, `credits_committed_unknown`, `credits_released`, `commit_failed`, `byok_generate`, `byok_chat`, `local_generate`, `mock_chat` and `credits_purchased` (a top-up; `credits` is the amount minted).

Every generate and chat event carries a `feature` in its payload: the request's `feature` tag, or `other`. Commit events also carry `model` and, when the provider reported usage, `actual_tokens` (`prompt_tokens`, `completion_tokens`, `total_tokens`). Chat settlement events (commit, release, commit_failed and the BYOK/local/mock audit events) carry `provider` and `model` whenever the stream reported them. Payloads never contain prompt or response text. Ledger writes are best-effort: the gateway never fails a request over one, and logs each lost write as `ledger_event_dropped`, so totals derived from the ledger are a lower bound.

### `GET /v1/admin/usage/daily?from=YYYY-MM-DD&to=YYYY-MM-DD`

Per UTC day, every day in the range present (quiet days are zeros): `platformRequests`, `byokRequests`, `failedRequests`, `unknownUsageRequests`, `credits`, `promptTokens`, `completionTokens`, `purchasedCredits`, `activeUsers`. A request is counted once, by its terminal event; `mock_chat` and `local_generate` are excluded. Defaults to the last 30 days; at most 90; `400` otherwise. Reached through the gateway route of the same path.

### `GET /v1/admin/usage/users?from=&to=&sort=credits|requests&limit=&dailyLimit=`

The heaviest users in a range (default 25, at most 100), ordered by credits or requests. Per user: `platformRequests`, `byokRequests`, `failedRequests`, `credits`, `tokens`, `purchasedCredits`, `activeDays`, `peakDayRequests`, `heavyDays` (days with at least `dailyLimit` platform requests, default 100) and `mostPurchasesInADay`. Users whose only events are mock or local calls are left out.

### `GET /v1/admin/usage/users/{userId}?from=&to=`

One user's daily series (the same shape as `/v1/admin/usage/daily`) plus `purchases`: their top-ups in the range, newest first, at most 50.

### `GET /v1/users/{userId}/ledger`

Returns the user's 100 most recent events, newest first: `{ "events": [ … ] }`.

---

## Testing tips

- With `AUTH_MODE=dev` (default), no auth headers are needed — just pass `user_id` in bodies.
- Use `"force_mock": true` on `/v1/generate` to exercise the whole credit flow without a real provider key.
- Send an `Idempotency-Key` header to make ledger writes for a generate call deterministic.
- `make smoke` runs an end-to-end flow against a running stack.
