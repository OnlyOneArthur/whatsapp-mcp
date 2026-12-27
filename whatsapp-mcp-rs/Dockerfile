# Build both Rust binaries from the locked dependency set.  The SQLite C
# sources bundled by rusqlite need a C compiler in the builder only.
FROM rust:1.100.1-slim-bookworm AS builder
RUN apt-get update \
    && apt-get install -y --no-install-recommends build-essential ca-certificates \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY Cargo.toml Cargo.lock contracts.json ./
COPY src/ ./src/
RUN cargo build --release --locked \
        --bin whatsapp-mcp-server \
        --bin whatsapp-fts

# Runtime image matches the existing Compose contract: /data is the private
# data root, the MCP server runs over stdio, and UID/GID 10001 is non-root.
FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 whatsapp \
    && useradd --uid 10001 --gid 10001 --no-create-home --shell /usr/sbin/nologin whatsapp \
    && install -d -m 0700 -o 10001 -g 10001 /data

COPY --from=builder /src/target/release/whatsapp-mcp-server /usr/local/bin/whatsapp-mcp-server
COPY --from=builder /src/target/release/whatsapp-fts /usr/local/bin/whatsapp-fts

ENV WHATSAPP_MCP_DATA_DIR=/data
USER 10001:10001
WORKDIR /data
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/whatsapp-mcp-server"]
