FROM python:3.12-slim@sha256:df5f432ededef71dda688441d1e57f631b2427541ac6cce5cf65da41745d3f76 AS builder

COPY --from=ghcr.io/astral-sh/uv:0.13.8@sha256:5cc1805e2426484abca4ad46ea783bab281fdb225fd82d8ce6d66a81254bac85 /uv /usr/local/bin/uv

WORKDIR /app
COPY services/litellm_adapter/pyproject.toml services/litellm_adapter/uv.lock ./
# Install exactly what uv.lock pins, hashes included. --locked also fails the
# build when pyproject.toml has moved on without a new lock.
RUN uv sync --locked --no-dev --no-install-project --no-cache

FROM python:3.12-slim@sha256:df5f432ededef71dda688441d1e57f631b2427541ac6cce5cf65da41745d3f76 AS runtime

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PATH=/app/.venv/bin:$PATH \
    PORT=8080

RUN useradd --create-home --uid 10001 appuser
WORKDIR /app
COPY --from=builder /app/.venv ./.venv
COPY services/litellm_adapter/app ./app

USER appuser
EXPOSE 8080
CMD ["sh", "-c", "exec uvicorn app.main:app --host 0.0.0.0 --port ${PORT}"]

# Local stacks only: the scripted answers the mock provider replays.
FROM runtime AS dev
COPY pkg/contracts/testdata/chat ./fixtures

# Last, so a plain docker build makes the production image, without fixtures.
FROM runtime
