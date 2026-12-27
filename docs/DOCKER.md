# Docker and Compose packaging

Status: source packaging for Linux amd64. The earlier container runtime results
recorded below were verified with Docker 29.10.2 and Compose 5.8.1; current HEAD
validation is limited to rendered Compose config checks, locked Go/Rust builds,
and synthetic tests, not a container image build or container runtime run. No
container image is published. Live WhatsApp pairing, message delivery, and
GUI-client behavior remain unverified in a container. Read
[SECURITY.md](../SECURITY.md) before exposing any data path.

## What this topology does

```text
host
└── compose network
    ├── whatsapp-bridge container
    │   ├── image whatsapp-mcp-bridge:local (Go bridge + whatsapp-ops + healthcheck)
    │   ├── WhatsApp websocket via whatsmeow
    │   ├── HTTP listener on 127.0.0.1:8080 (inside its namespace only)
    │   └── /data named volume: messages.db + whatsapp.db
    └── whatsapp-mcp-server container
        ├── image whatsapp-mcp-server:local from whatsapp-mcp-rs/Dockerfile
        ├── native Rust binary /usr/local/bin/whatsapp-mcp-server (stdio entrypoint)
        ├── /usr/local/bin/whatsapp-fts (explicit derived-index CLI, no Python runtime)
        ├── network_mode: service:whatsapp-bridge
        ├── reaches the bridge at 127.0.0.1:8080
        ├── /data mounted read-only
        └── optional writable /fts only in the opt-in FTS override
```

The bridge has **no published ports**. A normal sibling container gets its own
network namespace, so the bridge's `127.0.0.1:8080` is not reachable from that
sibling. The MCP container deliberately shares the bridge's network namespace
with `network_mode: "service:whatsapp-bridge"`; that is why it can use the
bridge's loopback address without changing the bridge bind address to
`0.0.0.0`. The MCP server remains stdio-only and exposes no port.

## Threat model

Protected assets are the linked-device session (`whatsapp.db`), message history
(`messages.db`), the bearer token, and any media retained in the volume.

Controls in this packaging:

- `.dockerignore` excludes `.git`, stores, `*.db` and sidecars, `.env*`, backups and archives,
  virtual environments, orchestration state, and build output. `whatsapp-mcp-rs/.dockerignore`
  whitelists only the Rust manifest/lockfile, contracts, and source; `target`, databases,
  secrets, and backups never enter that build context. Real session material must never
  enter any build context.
- Both images run as UID/GID `10001`, not root. The bridge `/data` volume directory is
  created `0700` and owned by that UID; the native MCP image uses the same UID and has
  no Python runtime.
- Both containers use `read_only: true`, `tmpfs: /tmp`, `cap_drop: [ALL]`, and
  `no-new-privileges:true`. No Docker socket is mounted. The only optional writable
  mount is the private derived FTS directory at `/fts` under the FTS override; `/data`
  remains read-only for the MCP container.
- The bridge has no host-published ports. The MCP container shares the bridge
  namespace and mounts `/data` read-only.
- The bridge keeps its authentication, exact-recipient allowlist, action gates,
  and fail-closed defaults. An empty token means read-only operation; an empty
  allowlist permits no send or reaction.
- `stop_grace_period: 35s` exceeds the Go bridge's `30s` shutdown timeout, so
  Docker sends `SIGTERM` and allows the bridge to drain before `SIGKILL`.

Residual risk: the host root, anyone who can use the Docker daemon, and anyone
who can read the volume can read the session and message data. This topology
does not add encryption at rest, per-user isolation, or remote authentication.
Do not publish the bridge port, add a Docker socket, or attach an MCP client to
an untrusted host. The two containers intentionally share a network namespace;
do not run unrelated processes in the MCP container.

## Build and start

From the repository root:

```bash
docker compose config -q
docker compose --profile mcp build
docker compose up -d whatsapp-bridge
docker compose logs -f whatsapp-bridge
```

The bridge image builder uses Go 1.26, matching `whatsapp-bridge/go.mod`
(`go 1.26.0` and `toolchain go1.26.12`), and builds with `go build
-mod=readonly`. A Go 1.24 image cannot build this module as written. The
`whatsapp-mcp-server` image is the native Rust multistage build from
`whatsapp-mcp-rs/Dockerfile`: its builder pins `rust:1.100.1-slim-bookworm`,
builds `whatsapp-mcp-server` and `whatsapp-fts` with `cargo build --release
--locked`, and its Debian bookworm-slim runtime installs both under
`/usr/local/bin/`. Its default entrypoint is `/usr/local/bin/whatsapp-mcp-server`,
it contains no Python interpreter, and its `/data` is mode `0700` owned by
`10001:10001`. The bridge and MCP images are tagged `whatsapp-mcp-bridge:local`
and `whatsapp-mcp-server:local`. The bridge binary keeps CGO for SQLite; the
standalone healthcheck helper is built with `CGO_ENABLED=0`.

### Pairing

The first start has no session and normally prints a QR code. Compose without a
TTY suppresses interactive QR output, so pair with an attached terminal:

```bash
docker compose stop whatsapp-bridge
docker compose run --rm -it whatsapp-bridge
```

Scan the QR with WhatsApp, wait for the linked-device confirmation, then press
`Ctrl-C`. The session is stored in the named volume. Start the long-running
service again:

```bash
docker compose up -d whatsapp-bridge
```

Do not run the pairing container and the service container against the same
volume at the same time. Pairing that emits "code_expired" has not linked an
account; start over with a fresh QR.

## Configuration

Copy `.env.example` to a private `.env` in the repository root, or export the
same variables in your launcher. The compose file loads `.env` only when it
exists and passes explicit fail-closed defaults otherwise.

| Variable | Default in compose | Effect |
| --- | --- | --- |
| `WHATSAPP_MCP_DATA_DIR` | `/data` | Fixed inside both containers. |
| `WHATSAPP_MCP_BRIDGE_TOKEN` | empty | Empty means no authenticated writes. Generate with `openssl rand -hex 32`. |
| `WHATSAPP_MCP_ALLOWED_RECIPIENTS` | empty | Exact JIDs only; empty allows no recipient. |
| `WHATSAPP_MCP_ENABLE_TEXT_SEND` | `0` | Must be exactly `1` to enable text sends. |
| `WHATSAPP_MCP_ENABLE_REACTION_SEND` | `0` | Must be exactly `1` to enable reactions. |
| `WHATSAPP_MCP_ENABLE_GROUP_INFO` | `0` | Must be exactly `1` to enable live group info. |
| `WHATSAPP_MCP_ENABLE_PROFILE_PICTURE` | `0` | Must be exactly `1` to enable bounded profile-picture metadata; reuses the token and exact allowlist. |
| `WHATSAPP_MCP_FTS_DB_PATH` | unset | Optional absolute derived-index path; leave unset in base Compose and use `docker-compose.fts.yml` to opt in. |
| `WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD` | `0` | Must be exactly `1` to enable media downloads. |
| `WHATSAPP_MCP_ENABLE_MEDIA_SEND` | `0` | Must be exactly `1` to enable staged media sends. |
| `WHATSAPP_MCP_MEDIA_SEND_DIR` | empty | Absolute private staging directory; required for media sends. |
| `WHATSAPP_MCP_ENABLE_MESSAGE_EDIT` | `0` | Must be exactly `1` to enable message edits. |
| `WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE` | `0` | Must be exactly `1` to enable revokes. |
| `WHATSAPP_MCP_ENABLE_MARK_READ` | `0` | Must be exactly `1` to enable read receipts. |

The image does not copy `.env`; it is read at runtime. The token must match in
both services. There is no unauthenticated fallback. Profile-picture metadata is
disabled by default; enabling it requires the exact canonical JID in
`WHATSAPP_MCP_ALLOWED_RECIPIENTS` and returns metadata only, never image bytes.
The native MCP image has no Python, `uv`, virtual environment, or Python package
configuration; `WHATSAPP_MCP_DATA_DIR` inside both containers is fixed to `/data`
and the bridge remains the sole writer.

### Opt-in derived FTS index

The base Compose model leaves FTS disabled, mounts no FTS directory, and does
not set `WHATSAPP_MCP_FTS_DB_PATH`; `/data` stays read-only for the native Rust
MCP server and the root filesystem stays read-only. The separate
`docker-compose.fts.yml` override is not loaded automatically. It adds only a
private writable bind mount at `/fts` for the MCP server, sets
`WHATSAPP_MCP_FTS_DB_PATH=/fts/fts-index.db`, and leaves the default MCP
entrypoint `/usr/local/bin/whatsapp-mcp-server` unchanged.

Prepare an existing private host directory outside `/data`, with mode `0700`
and owned by container UID/GID `10001:10001` (use the mapped equivalent if your
host remaps ownership; the CLI validates the exact private mode and needs write
access as that UID). `create_host_path: false` makes Compose refuse a missing
directory. Mount only this derived-index directory, never message or session
databases, their sidecars, or a shared public directory; do not point
`WHATSAPP_MCP_FTS_HOST_DIR` at `/data` or a session directory:

```bash
FTS_DIR="$HOME/whatsapp-fts"
install -d -m 0700 "$FTS_DIR"
sudo chown 10001:10001 "$FTS_DIR"
WHATSAPP_MCP_FTS_HOST_DIR="$FTS_DIR" docker compose \
  -f docker-compose.yml -f docker-compose.fts.yml \
  --profile mcp run --rm -T whatsapp-mcp-server
```

Use that two-file form in an MCP client launcher when FTS is desired. The
native MCP image also contains the explicit CLI at
`/usr/local/bin/whatsapp-fts`. Stop the MCP client/server before index
maintenance or purge, and override the entrypoint (otherwise the container
starts the stdio MCP server):

```bash
WHATSAPP_MCP_FTS_HOST_DIR="$FTS_DIR" docker compose \
  -f docker-compose.yml -f docker-compose.fts.yml \
  --profile mcp run --rm -T \
  --entrypoint /usr/local/bin/whatsapp-fts \
  whatsapp-mcp-server sync

WHATSAPP_MCP_FTS_HOST_DIR="$FTS_DIR" docker compose \
  -f docker-compose.yml -f docker-compose.fts.yml \
  --profile mcp run --rm -T \
  --entrypoint /usr/local/bin/whatsapp-fts \
  whatsapp-mcp-server --purge

WHATSAPP_MCP_FTS_HOST_DIR="$FTS_DIR" docker compose \
  -f docker-compose.yml -f docker-compose.fts.yml \
  --profile mcp run --rm -T \
  --entrypoint /usr/local/bin/whatsapp-fts \
  whatsapp-mcp-server
```

The supported arguments are `sync` (or `--sync`) to reconcile derived rows from
the read-only source, `--purge` to remove only a verified supported FTS index
and its SQLite sidecars, and `-h`/`--help` to print help; no arguments (the last
command above) prints help, while unknown or multiple arguments exit with status 2. The CLI uses
`WHATSAPP_MCP_FTS_DB_PATH` and optional `WHATSAPP_MCP_DATA_DIR` (fixed to `/data`
inside the MCP container under the base variables). It requires an absolute
parent path mode `0700` and a regular non-symlink index file mode `0600`, and
refuses symlink components, hardlinks, paths aliasing `messages.db`,
`whatsapp.db` or their `-wal`/`-shm`/`-journal` sidecars, insecure permissions,
non-FTS/malformed index files, and orphan or invalid pre-existing sidecars.
`sync` fails if existing sidecars are present, and `--purge` removes only the
verified derived index plus its sidecars, never `/data`, source databases,
source media, credentials, or unknown files. No source schema change is made.

To disable FTS, use the base Compose form again and keep
`WHATSAPP_MCP_FTS_DB_PATH` commented in `.env`; the base image still contains
`whatsapp-fts` but it is only invoked through an explicit entrypoint override.

### Run MCP over stdio

The MCP service is in the `mcp` profile so `docker compose up` does not start an
interactive stdio process by default. Its native Rust entrypoint is
`/usr/local/bin/whatsapp-mcp-server` and it speaks MCP over stdio with no HTTP
listener or Python runtime. For a client that can launch a command, use a
command equivalent to:

```bash
docker compose --profile mcp run --rm -T whatsapp-mcp-server
```

The `-T` flag disables pseudo-TTY allocation so JSON-RPC stays on stdout. The
container waits for JSON-RPC on stdin, reaches the bridge through the shared
namespace, and exits when stdin closes. Do not add a published port: the MCP
server is not an HTTP service.

### Downloaded media files

`download_media` returns an absolute path under `/data/media/...` inside the
bridge container's mounted volume. That path is container-internal: the tool
result does not carry the media bytes and does not imply the file is readable on
the host. Do not mount `/data` into an unrelated container or copy the volume to
reach it. Extract only the selected file from the running bridge container into
an explicit private host directory, keeping shell quoting around both paths:

```bash
umask 077
install -d -m 0700 "$HOME/whatsapp-media"
docker compose cp \
  "whatsapp-bridge:/data/media/<chat-hash>/<message-hash>/<sanitized-filename>" \
  "$HOME/whatsapp-media/selected-file"
chmod 600 "$HOME/whatsapp-media/selected-file"
```

Replace the quoted source placeholders with the exact returned path; never copy
the whole volume or session database. This extracts one selected file only,
leaves the API response shape unchanged, and requires a running bridge container
and its existing `/data` volume.

## Volume permissions, backup, and restore

The image creates `/data` with mode `0700`, owner `10001:10001`; the named volume
inherits that ownership on first use. Verify on your host:

```bash
docker compose run --rm --entrypoint id whatsapp-bridge
docker compose run --rm --entrypoint stat whatsapp-bridge -c '%a:%u:%g %n' /data
```

Back up the whole volume, including both databases and sidecars, while both
services are stopped:

```bash
mkdir -p backups
docker compose stop
docker run --rm --user 0 \
  -v whatsapp-mcp-revival_whatsapp_data:/data:ro \
  -v "$PWD/backups":/backup \
  debian:bookworm-slim \
  tar -C /data -czf /backup/whatsapp-data.tgz .
```

Restore into a **new** project/volume, never over a live volume:

```bash
docker volume create whatsapp-mcp-restore_whatsapp_data
docker run --rm --user 0 \
  -v whatsapp-mcp-restore_whatsapp_data:/data \
  -v "$PWD/backups":/backup \
  debian:bookworm-slim \
  sh -c 'tar -C /data -xzf /backup/whatsapp-data.tgz && chown -R 10001:10001 /data'
docker compose -p whatsapp-mcp-restore up -d whatsapp-bridge
```

A restore cannot reactivate a session revoked by WhatsApp. Keep the original
volume until the restored copy has been checked. Never merge or delete live
database files; use a copy. Preserve unknown files, additive tables, media, and
any legacy volume/checkout files across upgrades and restores; older native
binaries ignore additive tables they do not understand. Upgrade and rollback
replace only the bridge and native Rust MCP binaries/images (locked builds from
`whatsapp-mcp-bridge`/`whatsapp-mcp-server` tags or rebuilt `whatsapp-mcp-rs`
image), never the data volume; no Python runtime or data migration is required.
Stop both services before copying or replacing images, keep the current volume
untouched, and use a fresh copy for session-store downgrade verification as
described in the README.

### One-shot application database backup

The bridge image also contains `whatsapp-ops`, which can create a one-shot
backup of only the application `messages.db`. This excludes the session
`whatsapp.db`; it is separate from the full-volume backup and restore drill
above, not a replacement for it. Use an explicit private host directory outside
`/data`, owned by the container UID/GID `10001:10001`, with mode `0700` (for
example, `sudo chown 10001:10001 "$BACKUP_DIR"` on a host where that UID is not
your login user):

```bash
BACKUP_DIR="$HOME/whatsapp-backups"
install -d -m 0700 "$BACKUP_DIR"
sudo chown 10001:10001 "$BACKUP_DIR"
docker compose run --rm --no-deps \
  --entrypoint /usr/local/bin/whatsapp-ops \
  -v "$BACKUP_DIR:/backup" \
  whatsapp-bridge backup --data-dir /data \
  --output "/backup/messages-$(date -u +%Y%m%dT%H%M%SZ).db"
```

The tool opens the source read-only, writes a consistent `VACUUM INTO` copy with
mode `0600`, refuses to overwrite an existing output, and never includes the
session database. Keep the host directory private and do not mount `/data` into
an unrelated container or expose the session database for this operation. The
full-volume commands above remain the path for saving both databases and
sidecars.

## Graceful stop and health

```bash
docker compose stop -t 35 whatsapp-bridge
```

The container exits with status 0 after `SIGTERM` in the tested fresh-volume
case. Fatal startup errors, including invalid storage configuration, session
store failures, exhausted connection retries and an unstable initial
connection, exit nonzero so the restart policy can act. The Compose-wide
`stop_grace_period` is 35 seconds, longer than the Go drain timeout. If the drain
exceeds it, Docker may still send `SIGKILL`; inspect logs and do not treat a
forced exit as clean.

The bridge image uses `/usr/local/bin/healthcheck`, a small Go helper built with
`CGO_ENABLED=0`. With no flags it calls the fixed
`http://127.0.0.1:8080/livez` and accepts only HTTP 204. `/livez` proves
the process is alive; it does **not** prove a WhatsApp session is linked or
healthy. Compose runs `healthcheck -ready`, which calls the fixed
`http://127.0.0.1:8080/readyz` and accepts only HTTP 204. `/readyz` returns 503
until the API routes are registered and the WhatsApp session is connected and
logged in; it also returns 503 on disconnection and after `LoggedOut`. The MCP
container waits for the bridge health condition before start.

Two intentional design choices are worth calling out:

- `/livez` is process liveness only. A `LoggedOut` event does not automatically
  cancel the process, because that would race the SDK's session deletion; it
  latches `/readyz` to 503 instead. Operators review the logs and restart the
  container deliberately.
- SQLite stays in `DELETE` journal mode because the MCP server mounts `/data`
  read-only. WAL mode needs `-shm` writes that fail on a read-only mount;
  `restart: unless-stopped` recovers crash journals on the writable bridge
  container.

## Verification history

The Docker runtime results below are historical evidence from an earlier
baseline with Docker 29.10.2 and Compose 5.8.1, not a runtime verification of
the current HEAD. On the current HEAD, validation is limited to rendered
Compose config checks and locked Go/Rust build plus synthetic test checks; no
image build or container runtime run was performed.

Earlier baseline runtime verification (with the earlier Python MCP image):

- `docker compose config -q`: pass.
- `docker compose build` for both images: pass.
- Image runtime users: `10001:10001`; no exposed/published ports.
- Fresh named volume: bridge `/livez` returned 204, `/data` mode
  `700:10001:10001`, `messages.db` and `whatsapp.db` created, root filesystem
  read-only, stop exit status 0.
- MCP: UID `10001`, read-only volume, loopback reachability to `/livez` returned
  204, MCP `initialize` and `tools/list` succeeded over stdio with all 17 tools
  (baseline 13 plus `get_group_info`, `edit_message`, `revoke_message`,
  `mark_read`).
- Restored-volume copy: bridge started with the real healthcheck and stopped
  with exit status 0; this used synthetic volume data only.

Current HEAD checks are limited to `docker compose --env-file /dev/null ...
config --no-env-resolution` rendering for the base and opt-in FTS models, plus
the repo's locked Go/Rust builds and synthetic tests (including the native
`TestRustMCP` Go/Rust stdio roundtrip). These do not verify image build,
container startup, native Rust image runtime, `/fts` mount/ownership behavior,
container `whatsapp-fts` CLI invocation, volume ownership at runtime, or network
behavior in a container.

Not verified in a container: native Rust MCP image build/runtime, its 26-tool
contract under Docker, `whatsapp-fts` sync/purge entrypoint overrides, live QR
scanning or session linking, live message/reaction/quote/edit/revoke/read-receipt
delivery, media execution, GUI clients, ARM64 or non-Linux hosts, container
image signing, and published-image supply chain. The earlier baseline host had
an unrelated process already listening on `127.0.0.1:8080`; the container was
verified then to have no published ports and to keep its own loopback listener.
