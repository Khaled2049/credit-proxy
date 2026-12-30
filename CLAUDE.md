# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Artifacts

**Never publish an Artifact without explicit permission.** This overrides the
default behaviour of publishing finished work proactively — assume the answer is
no unless asked.

Deliver documents, reports, plans and reviews as files in the repo, and say where
they landed. If a shareable link would genuinely help, ask first and wait for a
yes before publishing.

## Commands

```bash
# Run all tests
go test ./...

# Run tests for a single package
go test ./cmd/usage/...
go test ./pkg/tokens/...

# Format code
make fmt

# Run a single service locally (requires Redis/Postgres running)
make run-gateway
make run-usage
make run-llmproxy
make run-ledger

# Full stack via Docker
make docker-up
make docker-down
make docker-logs

# End-to-end smoke test (requires running stack)
make smoke

# BDD smoke suite: INITIAL_CREDITS=0, and Redis plus the internal services
# published on loopback (docker-compose.smoke.yml) so it can seed balances
make docker-up-smoke
make smoke-bdd
```

## Architecture

Three Go services own gateway, billing, and ledger behavior. The private provider
adapter is Python/FastAPI under `services/litellm_adapter` and uses LiteLLM.
Shared wire types remain in `pkg/contracts`. `cmd/llmproxy` is retained only as
rollback/reference code and is not built by Compose or the deploy workflow.

**Request flow for `POST /v1/generate` (gateway):**

*Platform-credits path (default):*
1. Authenticate caller (`pkg/auth` — OIDC + Firebase token; dev mode skips OIDC)
2. Estimate token cost (`pkg/tokens`) → check platform daily cap → reserve per-user credits in usage (Redis Lua scripts)
3. Emit `credits_reserved` ledger event (fire-and-forget)
4. Call llmproxy via `INTERNAL_SERVICE_TOKEN`-authenticated request → configured provider (Gemini/OpenAI/Anthropic/mock)
5. On LLM failure: a definite refusal releases the reservation and emits
   `credits_released`. A timeout, a dropped connection or a caller that hung up
   commits the full hold and emits `credits_committed_unknown`, because the
   provider may have done the work (`httpx.OutcomeUnknown`). The adapter gives up
   at 120 s, the gateway at 150 s and the hold expires at 180 s; keep that order
6. On success: commit reservation with actual token count (Lua reconciles over/under-spend)
7. Emit `credits_committed` ledger event

**Request flow for `POST /v1/chat` (gateway):** the streaming, tool-calling
endpoint the assistant uses. Same trust chain and the same reserve/commit
arithmetic, but the response arrives in pieces, so settlement is a state
machine rather than one decision:

1. Validate (`version`, required `max_output_tokens`, prompt size), resolve the
   billing user, and check the chat rate bucket
   (`MAX_CHAT_REQUESTS_PER_MINUTE_PER_USER` — separate from generate's, because
   one assistant run is several chat calls)
2. Refuse platform-funded work when `PLATFORM_INFERENCE_ENABLED=false`; BYOK and
   `force_mock` still pass (`force_mock` is refused with 400 unless
   `ALLOW_FORCE_MOCK=true`)
3. Reserve **before writing a byte**, so a refusal is an HTTP status rather than
   an error frame after a 200
4. Relay llmproxy's SSE frames, rewriting `credits` on the `usage` event
5. Settle: reported usage commits the real cost; a refusal before any output
   releases; **anything else commits the full hold** — a dropped stream, a
   client hangup or a missing usage block all leave the platform unable to know
   what it was charged (`credits_committed_unknown` in the ledger)

Settlement runs on a context detached from the request
(`context.WithoutCancel`), because the most common reason a stream ends early is
the client disconnecting — which would otherwise cancel the commit too.

`stream: false` is served by letting llmproxy aggregate the same provider stream
into one `ChatResponse`, so there is one aggregation implementation.

*BYOK path (`byok_provider` + `byok_api_key` present):*
1. Skip credit reservation entirely
2. Call llmproxy with BYOK fields; LiteLLM uses the credential only for that request
3. Emit `byok_generate` ledger event (audit only — no credit impact)

**Service ports:**
| Service | Port | Backing store |
|---------|------|---------------|
| gateway | 8080 | — |
| usage   | 8081 | Redis 7 |
| llmproxy| 8082 | LiteLLM / provider APIs |
| ledger  | 8083 | Postgres 16 |

**Usage service (Redis):** Credit state lives in three Redis key types:
- `user:credits:<userID>` — integer balance per user
- `reservation:<reservationID>` — hash with `user_id`, `amount`, `status`
- `platform:daily:<YYYY-MM-DD>` — integer counter of non-BYOK requests today (auto-expires after 25 h)
- `platform:credits:<YYYY-MM-DD>` — credits held platform-wide today (auto-expires after 25 h)

All mutations (reserve/commit/release) run as Lua scripts (`reserveScript`, `commitScript`, `releaseScript`) for atomicity. Commit script reconciles estimated vs. actual spend by adjusting balance inline and never fails for lack of funds: usage above the hold is charged even if it takes the balance negative, so the platform never absorbs a cost it already incurred, and a user in debt is refused at the next reservation. Commit and release also reconcile `platform:credits:<day>` inside the same script, so the platform budget and the user balance cannot drift apart. A fourth script (`platformDailyScript`) atomically increments the daily counter and rejects the request if it has reached `PLATFORM_DAILY_REQUEST_LIMIT` — this check runs before any per-user credit reservation and is skipped entirely for BYOK requests.

A fifth script (`platformCreditsScript`) does the same for *credits*: the
request cap bounds how many calls are made, this bounds how large they are,
which matters once one assistant run makes several tool-calling round trips. It
charges the estimate at reservation and reconciles on commit/release, so
`commitScript` and `releaseScript` both return the reserved amount as a third
element. Credits are money, so `PLATFORM_DAILY_CREDIT_LIMIT` is a daily spend ceiling;
with expensive models selectable it can bind before the request cap does.

**Ledger service (Postgres):** Append-only `ledger_events` table. Idempotency enforced via `ON CONFLICT (idempotency_key) DO UPDATE` (upsert is a no-op). The schema and its grants live in `cmd/ledger/db.go` and are idempotent. Locally they apply at startup; in production the deploy runs `ledger migrate` as the Neon owner, and the service runs as `creditproxy_ledger`, which may only insert and read (see `docs/ledger-database.md`). A new query that needs another privilege needs a grant there. Indexed by `(user_id, created_at)` and `created_at` for usage reporting.

**Usage tags:** `GenerateRequest` and `ChatRequest` take an optional `feature`, which the gateway folds into a closed list (`cmd/gateway/feature.go`, KEEP IN SYNC with `USAGE_FEATURES` in taleTribe-agents) and records on every ledger event, along with the model and token split. It is reporting only and never affects billing. Admins read aggregates through `GET /v1/admin/usage/daily` (ledger) and `GET /v1/admin/platform/today` (usage); the gateway's `auth.RequireAdmin` checks the caller and a revocation-checked admin claim on the forwarded Firebase token before proxying. The Firebase Functions runtime is an allowed gateway caller for these routes. Ledger writes stay best-effort; a lost one logs `ledger_event_dropped`.

**Chat providers:** LiteLLM translates Gemini, OpenAI, and Anthropic into the
same normalized streaming/tool-call contract. The mock still replays fixtures
from `pkg/contracts/testdata/chat/`: `__script: <fixture>` selects one,
`__delay: <ms>` paces frames, and `__script: hang` waits for cancellation.

llmproxy does not open its SSE response until the first event, so a provider
that fails before producing anything still returns a real HTTP status. That is
what lets the gateway tell "nothing was billable" from "the stream died
partway".

**LLM proxy:** Supports a curated Gemini, OpenAI, and Anthropic catalog plus mock.
Server-wide provider is selected via `LLM_PROVIDER`/`PLATFORM_MODEL`; per-request
BYOK overrides it. Requires `INTERNAL_SERVICE_TOKEN` when configured. Catalog and
credential checks use `/v1/providers` and `/v1/providers/validate`.

**Model selection and pricing:** `ChatRequest.model` (`provider/model`) lets a
writer pick a platform model. Precedence is BYOK > `model` > `route_alias` >
`PLATFORM_MODEL`. Credits are money: usage is billed at the model's published
per-token price divided by `CREDIT_MICRO_USD` (`pkg/pricing`, integer
picodollars), so a pricier model costs more credits.

- **The gateway decides the model on a metered request.** It resolves the
  model from its cached catalog, prices the hold at it, and forwards it as
  `priced_model`, which the adapter runs as named without resolving the route
  or default again. Otherwise a route or default change inside the catalog
  TTL would bill one model and run another. The gateway always overwrites a
  caller's `priced_model`.

- **Platform credits pay for one model, `gemini/gemini-3.5-flash-lite`.** It is
  the only catalog entry with `"platform": true`; every other model runs only
  on a writer's own key, which ignores the flag. Platform keys for Anthropic or
  OpenAI therefore add nothing for platform users. Offering another model on
  credits is a cost decision: flip its flag and update
  `test_platform_offers_only_gemini_flash_lite`. The default and route models
  (`PLATFORM_MODEL`, `ROUTE_*`) are operator settings and need no flag, so keep
  them on cheap models too.
- **Prices are not hand-edited.** `make refresh-prices` regenerates
  `services/litellm_adapter/app/prices.generated.json` from LiteLLM's public
  price map; prices change only through a reviewed commit of that file. The
  adapter never fetches prices at runtime, and LiteLLM's bundled copy is not
  used (it lags new models).
- **`/v1/providers` is the billing source.** Each model carries `platform`
  (offered to platform users, set in `catalog.json`), `available` (offered,
  priced, and its provider's platform key is set; every priced platform model
  under `LLM_PROVIDER=mock`), `pricing`, `context_window` and
  `max_output_tokens`; `platform` at the top level names the default and routed
  models. The gateway caches it for a minute (`cmd/gateway/pricing.go`), keeps
  the last good copy if a refresh fails, and with no copy refuses metered work
  with 503 `pricing_unavailable` rather than guess a price.
- A requested model that is unknown, not offered, unpriced or unkeyed is
  refused with 400 `model_not_available` **before** any reservation. BYOK never
  needs a price and ignores `model`.
- The mock echoes a requested model in its frames, so model switching is
  testable end to end without keys.

**Token ceiling (`pkg/tokens`):** Reservations hold `tokens.Ceiling` — the UTF-8 byte length of everything the provider will see, plus a fixed 32-token overhead, plus `max_output_tokens`. A token never covers less than one byte, so this is an upper bound for any input, including long strings without spaces or digit runs that a word count would undercount. For `/v1/chat` the input is the serialized `messages`, `tools` and `tool_choice`, so tool schemas and tool-call arguments are reserved for too, and the same bytes are checked against `MAX_CHAT_INPUT_BYTES`. The ceiling over-reserves ordinary prose by roughly 4×; commit refunds the difference. `tokens.Estimate` (~1.3 tokens/word) survives only as llmproxy's fallback when a provider reports no usage.

**`pkg/` layout:**
- `auth/` — `Verifier` struct: OIDC caller verification + Firebase ID token verification. Three modes: `dev` (no checks), `dev_strict` (Firebase only), `production` (OIDC + Firebase). Used by gateway to resolve `billingUserID`.
- `contracts/` — all shared request/response structs
- `httpx/` — thin helpers: `ReadJSON`, `WriteJSON`, `PostJSON`, `NewHTTPClient`, plus `PostSSE` and `NewStreamingHTTPClient` for the chat hop. The streaming client sets no overall `Timeout` (that covers the whole body and would kill a long stream); it bounds response *headers* instead.
- `ids/` — prefixed ID generator (e.g. `ids.New("res")` → `res_<uuid>`)
- `tokens/` — token estimation heuristics and the reservation ceiling
- `pricing/` — catalog parsing, model resolution, and tokens → credits at a model's price

## Environment Variables

| Variable | Default (Docker) | Notes |
|----------|-----------------|-------|
| `GATEWAY_ADDR` | `:8080` | |
| `USAGE_ADDR` | `:8081` | |
| `PORT` | `8082` | LiteLLM adapter listen port in Docker |
| `LEDGER_ADDR` | `:8083` | |
| `REDIS_URL` | `redis://redis:6379` | |
| `POSTGRES_DSN` | `postgres://postgres:postgres@postgres:5432/creditproxy?sslmode=disable` | |
| `MIGRATE_ON_START` | `true` | `false` in production: skip schema setup and refuse an over-privileged login instead |
| `LLM_PROVIDER` | `mock` | Provider: `gemini`, `openai`, `anthropic`, `mock`. |
| `PLATFORM_MODEL` | `""` | Optional `provider/model` platform default. |
| `INITIAL_CREDITS` | `10000` | Free credits granted to new users on their first reservation (atomic `SetNX`); $1 of usage at the default `CREDIT_MICRO_USD` |
| `CREDIT_MICRO_USD` | `100` | One credit's value in micro-dollars ($0.0001). Usage is billed at the model's published price divided by this |
| `PLATFORM_DAILY_REQUEST_LIMIT` | `1400` | Hard ceiling on non-BYOK platform requests per UTC day. Keeps total usage under the LLM provider's free-tier RPD. BYOK requests are never counted. |
| `PLATFORM_DAILY_CREDIT_LIMIT` | `150000` | Hard ceiling on non-BYOK credits held per UTC day. Since credits are money this is a daily spend ceiling ($15 at the default `CREDIT_MICRO_USD`). |
| `PLATFORM_INFERENCE_ENABLED` | `true` | Kill switch. `false` refuses platform-funded inference at the gateway; BYOK and `force_mock` keep working. |
| `MAX_CHAT_REQUESTS_PER_MINUTE_PER_USER` | `60` | Per-user rate bucket for `/v1/chat`, separate from generate's. |
| `LOCAL_UNMETERED` | `false` | Must remain false with the hosted LiteLLM adapter; startup fails closed if enabled. |
| `ALLOW_FORCE_MOCK` | `false` (`true` in Compose) | Accept `force_mock`. Unmetered, so the gateway and adapter refuse to start with it on Cloud Run |
| `GEMINI_API_KEY` | `""` | Required when `LLM_PROVIDER=gemini` |
| `GEMINI_MODEL` | `gemini-2.0-flash` | |
| `OPENAI_API_KEY` | `""` | Required when `LLM_PROVIDER=openai` |
| `OPENAI_MODEL` | `gpt-4o-mini` | |
| `ANTHROPIC_API_KEY` | `""` | Required when `LLM_PROVIDER=anthropic` |
| `ANTHROPIC_MODEL` | `claude-sonnet-4-6` | |
| `USAGE_SERVICE_URL` | `http://usage:8081` | Gateway config |
| `LLM_PROXY_URL` | `http://llmproxy:8082` | Gateway config |
| `LEDGER_SERVICE_URL` | `http://ledger:8083` | Gateway config |
| `AUTH_MODE` | `dev` (Compose, `make run-gateway`) | **Required** — the gateway refuses to start if it is unset or unrecognized. `dev` skips all auth and is only for loopback; `dev_strict` requires a Firebase token and `FIREBASE_PROJECT_ID`; `production` requires OIDC + Firebase, `FIREBASE_PROJECT_ID` and `GCP_ALLOWED_CALLER_SA` |
| `FIREBASE_PROJECT_ID` | `""` | Required in `dev_strict` / `production` for Firebase token verification |
| `GCP_AUDIENCE` | `""` | OIDC token audience (production); derived from request Host if unset |
| `GCP_ALLOWED_CALLER_SA` | `""` | Comma-separated allowed caller emails or subject IDs; required in `production` (startup fails if empty) |
| `INTERNAL_SERVICE_TOKEN` | `""` | Shared secret gateway sends to llmproxy via `X-Internal-Token`; empty = no enforcement |
| `MAX_OUTPUT_TOKENS` | `8192` | Gateway hard cap on `max_output_tokens` per request |
| `MAX_PROMPT_CHARS` | `64000` | Gateway hard cap on `/v1/generate` prompt length in bytes |
| `MAX_CHAT_INPUT_BYTES` | `262144` | Gateway hard cap on `/v1/chat` serialized input (messages, tools, tool choice) |
| `MAX_REQUESTS_PER_MINUTE_PER_USER` | `10` | Per-user token-bucket rate limit at the gateway |

BYOK fields (`byok_provider`, `byok_api_key`, `byok_model`) in the request body override all env-var provider config for that request only.

Copy `.env.example` to `.env` before `docker compose up`.
