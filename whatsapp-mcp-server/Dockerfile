FROM ghcr.io/astral-sh/uv:0.13.15 AS uv

FROM python:3.11-slim-bookworm AS builder
COPY --from=uv /uv /uvx /bin/
ENV UV_COMPILE_BYTECODE=1 \
    UV_LINK_MODE=copy \
    UV_NO_CACHE=1
WORKDIR /app
COPY whatsapp-mcp-server/pyproject.toml whatsapp-mcp-server/uv.lock ./
RUN uv sync --locked --no-dev --no-install-project \
    && uv pip install --python /app/.venv/bin/python --no-deps "setuptools==84.2.1"
COPY whatsapp-mcp-server/ ./
RUN uv build --wheel --no-build-isolation --offline --out-dir /out \
    && uv pip install --python /app/.venv/bin/python --no-deps --no-index /out/*.whl

FROM python:3.11-slim-bookworm
RUN groupadd --gid 10001 whatsapp \
    && useradd --uid 10001 --gid 10001 --no-create-home --shell /usr/sbin/nologin whatsapp \
    && install -d -m 0700 -o 10001 -g 10001 /data
WORKDIR /app
COPY --from=builder /app/.venv /app/.venv
ENV PATH="/app/.venv/bin:$PATH" \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    WHATSAPP_MCP_DATA_DIR=/data
USER 10001:10001
STOPSIGNAL SIGTERM
ENTRYPOINT ["/app/.venv/bin/python", "-m", "whatsapp_mcp_server.main"]
