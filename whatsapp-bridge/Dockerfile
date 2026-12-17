# The module requires Go 1.26 (go.mod directive), so this image pins the
# matching toolchain rather than the older 1.24 toolchain.
FROM golang:1.26-bookworm AS builder
WORKDIR /src/whatsapp-bridge
COPY whatsapp-bridge/go.mod whatsapp-bridge/go.sum ./
RUN go mod download
COPY whatsapp-bridge/ ./
RUN CGO_ENABLED=1 go build -mod=readonly -trimpath -ldflags="-s -w" \
        -o /out/whatsapp-bridge . \
    && CGO_ENABLED=1 go build -mod=readonly -trimpath -ldflags="-s -w" \
        -o /out/whatsapp-ops ./cmd/whatsapp-ops \
    && CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags="-s -w" \
        -o /out/healthcheck ./cmd/healthcheck

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && apt-get clean \
    && rm -r /var/lib/apt/lists \
    && groupadd --gid 10001 whatsapp \
    && useradd --uid 10001 --gid 10001 --no-create-home --shell /usr/sbin/nologin whatsapp \
    && install -d -m 0700 -o 10001 -g 10001 /data

COPY --from=builder /out/whatsapp-bridge /usr/local/bin/whatsapp-bridge
COPY --from=builder /out/whatsapp-ops /usr/local/bin/whatsapp-ops
COPY --from=builder /out/healthcheck /usr/local/bin/healthcheck
ENV WHATSAPP_MCP_DATA_DIR=/data
USER 10001:10001
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/healthcheck"]
ENTRYPOINT ["/usr/local/bin/whatsapp-bridge"]
