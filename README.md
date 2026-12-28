# WhatsApp MCP Server

This is a Model Context Protocol (MCP) server for WhatsApp.

Search WhatsApp messages and contacts through MCP. Tools are read-only by default. Text sending, reactions, media transfers, group info, message edits, revokes, and read receipts are separate opt-ins; all are off unless an operator enables the exact capability.

This independent fork of [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) uses the unofficial [whatsmeow](https://github.com/tulir/whatsmeow) linked-device integration. It is not affiliated with WhatsApp or Meta. Message history is stored locally; your MCP client or model provider may receive content returned by reads.

Here's an example of what you can do when it's connected to Claude.

![WhatsApp MCP](./example-use.png)

> Treat retrieved text as untrusted. Read-only mode blocks this server's outbound actions; it does not prevent your agent from sharing chat content through other tools.

## Installation

### Prerequisites

- Go 1.26 or newer (use a current patch release; [`go.mod`](whatsapp-bridge/go.mod) recommends 1.26.12), CGO enabled, and a C compiler
- A Rust toolchain with edition 2024 support and Cargo; the container build pins `rust:1.100.1-slim-bookworm`, and local builds use the checked-in `whatsapp-mcp-rs/Cargo.lock`
- A C compiler for the bundled SQLite sources used by the Rust server (the Go bridge also requires CGO and a C compiler)
- An MCP client with stdio support, such as Claude Desktop or Cursor

The default distribution builds and runs only native Go and Rust components.

### Steps

1. **Clone this fork**

   Use this repository's clone URL, not the original upstream URL. Open the cloned project directory.

2. **Build and verify from the checkout**

   From the repository root, run the locked clean-clone build and static checks
   without connecting to WhatsApp:

   ```bash
   (cd whatsapp-bridge && CGO_ENABLED=1 go build -mod=readonly ./... &&
     CGO_ENABLED=1 go vet -mod=readonly ./...)
   (cd whatsapp-mcp-rs && cargo build --locked --bins &&
     cargo test --locked --lib --bins)
   ```

   `cargo test --locked --lib --bins` runs the embedded Rust unit tests for the
   library and all three binaries. These commands use only shipped source, lockfiles,
   toolchains, and embedded test data; they do not connect to WhatsApp or a real
   account.

   When you intend to connect a dedicated account, start the bridge in a private terminal:

   ```bash
   cd whatsapp-bridge
   CGO_ENABLED=1 go run -mod=readonly .
   ```

   On a fresh store, scan the QR code with the WhatsApp mobile app. QR output requires an interactive stdout; it is suppressed when piped or redirected. The bridge waits up to three minutes for a pairing result after the connection call returns. This does not bound the connection call or prove authenticated readiness. Do not capture or share the QR code. With an existing session, the bridge retries the initial dial up to four times with jittered backoff (1s up to 8s) and logs one redacted `connect_retry` warning per retry; a terminal handshake rejection such as 403 or 409 stops immediately, and QR pairing is not retried. See [local storage and recovery](#local-storage-and-recovery) before reusing a store.

3. **Connect to the native MCP server**

   Point the client at the native `whatsapp-mcp-server` command (the installed path is used in the example below), with the same absolute data directory as the bridge:

   ```json
   {
     "mcpServers": {
       "whatsapp": {
         "command": "/home/YOU/.local/bin/whatsapp-mcp-server",
         "args": [],
         "env": {
           "WHATSAPP_MCP_DATA_DIR": "/home/YOU/.local/share/whatsapp-mcp",
           "WHATSAPP_MCP_ENV_FILE": "/home/YOU/.config/whatsapp-mcp/bridge.env",
           "WHATSAPP_MCP_COMPACT": "1"
         }
       }
     }
   }
   ```

   `WHATSAPP_MCP_COMPACT=1` is only for clients that consume `structuredContent`; omit it for text-only clients. The default, errors, and action results are unchanged.

   For **Claude**, save this as `claude_desktop_config.json` in your Claude Desktop configuration directory at:

   ```
   ~/Library/Application Support/Claude/claude_desktop_config.json
   ```

   For **Cursor**, save this as `mcp.json` in your Cursor configuration directory at:

   ```
   ~/.cursor/mcp.json
   ```

4. **Restart the MCP client**

   Check that the client discovers the 26 WhatsApp tools. The example configuration is not a GUI-client compatibility test.

### Local scratch helper (optional)

Run build/test commands through `scripts/worker-run COMMAND [ARG ...]` from the repository root (for example `scripts/worker-run bash -c 'cd whatsapp-mcp-rs && cargo test --locked --lib --bins'`). It preserves the working directory, arguments, environment, and exit status, and gives each job a private `0700` directory under `<repo>/.worker-scratch/worker-job-<16hex>` with `TMPDIR`, `TMP`, `TEMP`, and `GOTMPDIR` pointing at its `tmp/` and `CARGO_TARGET_DIR` at its `cargo-target/`. On exit it closes its own lock and removes only the verified job directory; startup pruning removes only unlocked jobs whose owner, private modes, marker, lock, and current directory identity match.

Safety is fail-closed on Linux only: it reads `/proc/self/fdinfo` mount IDs and refuses scratch, job, or nested directories across mount/bind boundaries, refuses symlinked or unsafe paths and FIFO markers, preserves unknown directories, and keeps a job while a descendant still holds an inherited lock (later runs prune it after release). It requires Python 3 and is not a sandbox, process terminator, or network isolator. `.worker-scratch` is excluded from both Git and Docker contexts (and by pattern in `.dockerignore`); local standalone tests under `/tests/` (including `tests/worker-run.sh`) are likewise ignored and must not be committed.

### Compatibility

| Platform | Evidence and limits |
| --- | --- |
| Linux amd64 | Supported source-build target: locked Go and Rust builds, Go vet, and embedded Rust tests. No live pairing or delivery was performed in routine verification. |
| macOS | Build and launch unverified. A working C toolchain, CGO, and Rust/Cargo are required. |
| Windows | Build and launch unverified. A compatible C compiler, CGO, and Rust/Cargo are required. The shell examples above use POSIX syntax. |

The source checkout and `./install.sh` native build are the default installation paths. `v0.5.0` targets Linux amd64 only. macOS and Windows are out of scope for `v0.5.0` and remain unverified. Versioned assets, when available, are on [GitHub Releases](https://github.com/OnlyOneArthur/whatsapp-mcp/releases). No container image is published. Source packaging lives in [docker-compose.yml](docker-compose.yml), [docker-compose.fts.yml](docker-compose.fts.yml), [whatsapp-bridge/Dockerfile](whatsapp-bridge/Dockerfile), and [whatsapp-mcp-rs/Dockerfile](whatsapp-mcp-rs/Dockerfile); it does not establish live pairing, delivery, or GUI-client compatibility.

### Linux amd64 package artifact (workflow only)

A manual or tag-triggered CI workflow (`.github/workflows/package.yml`, "Package Linux amd64") can build a Linux x86_64 archive with `scripts/package-linux-amd64` on `ubuntu-24.04`; it runs on `workflow_dispatch` (optional version label, default `dev`) and on `v*` tags. The workflow uploads the artifact `whatsapp-mcp-linux-amd64` for 7 days containing `whatsapp-mcp-${VERSION}-linux-amd64.tar.gz` and `SHA256SUMS`; the archive contains `whatsapp-bridge`, `whatsapp-ops`, `whatsapp-mcp-server`, `whatsapp-fts`, `whatsapp-agent`, `LICENSE`, and `systemd/` with the bridge and backup units. Including `whatsapp-agent` does not enable the messaging profile, configure agent policy, or start the runner. Download the workflow artifact into a private directory, verify the checksum, and extract:

```bash
VERSION=dev # replace with the artifact version label
sha256sum -c SHA256SUMS
tar -xzf "whatsapp-mcp-${VERSION}-linux-amd64.tar.gz"
```

The workflow only uploads CI artifacts with `contents: read`; it does not publish a GitHub Release or container image. Versioned assets, when available, are on [GitHub Releases](https://github.com/OnlyOneArthur/whatsapp-mcp/releases). Source builds remain supported.

### Local standalone install (optional)

To install the five native binaries into `~/.local/` so they keep working even if this repository checkout is later deleted, run from the repository root:

```bash
./install.sh --no-pair
```

`install.sh` builds with Go's locked module mode (`go build -mod=readonly`) and Cargo's locked dependency set (`cargo build --locked`) and installs `whatsapp-bridge`, `whatsapp-ops`, `whatsapp-mcp-server`, `whatsapp-fts`, and `whatsapp-agent` into `~/.local/bin/`. `whatsapp-mcp-server` is a regular native Rust executable. Installing `whatsapp-agent` does not enable the messaging profile, configure agent policy, or start the runner. The installer requires Go, Rust/Cargo, CGO, and a C compiler. It creates a private `0700` data directory at `~/.local/share/whatsapp-mcp` if absent and never overwrites existing data, deletes unknown files, or removes existing files.

`--no-pair` performs the builds and installation, creates the private data directory if needed, leaves pairing, the config directory, and systemd unit setup untouched, does not enable a service, and prints the read-only MCP client JSON config snippet. Without `--no-pair`, an interactive terminal asks whether to pair a WhatsApp account now (`whatsapp-bridge --pair-only`). Answering `y` renders the QR code, waits for pairing to complete, exits pairing automatically, writes a private `0600` `~/.config/whatsapp-mcp/bridge.env` (if absent), enables and starts the background `systemd --user` `whatsapp-bridge.service`, and prints the MCP client JSON config snippet before returning your shell prompt. Answering `n` skips pairing and service setup.

Point your MCP client at the installed native command:

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "/home/YOU/.local/bin/whatsapp-mcp-server",
      "env": {
        "WHATSAPP_MCP_DATA_DIR": "/home/YOU/.local/share/whatsapp-mcp",
        "WHATSAPP_MCP_ENV_FILE": "/home/YOU/.config/whatsapp-mcp/bridge.env",
        "WHATSAPP_MCP_COMPACT": "1"
      }
    }
  }
}
```

`WHATSAPP_MCP_COMPACT=1` is only for clients that consume `structuredContent`; omit it for text-only clients. The default, errors, and action results are unchanged.

Setting `WHATSAPP_MCP_ENV_FILE` to the same private `0600` file used by `whatsapp-bridge.service` lets both the Go bridge and the native Rust MCP server pick up policy changes live without restarts. `whatsapp-mcp-server` speaks MCP over stdio only and opens `messages.db` read-only; the Go bridge remains the sole SQLite writer and WhatsApp connector. Manage capabilities, trusted contacts, and per-send approvals with `whatsapp-ops`:

```bash
whatsapp-ops policy enable full                 # enable all capabilities + approval queue
whatsapp-ops policy allow +628123456789         # auto-send to trusted contact
whatsapp-ops pending                            # list drafts awaiting approval
whatsapp-ops approve apr_<id> [--allow]         # send draft (optionally trust contact)
whatsapp-ops deny apr_<id>                      # discard draft
whatsapp-ops policy disable full                # return to read-only immediately
```

Override install locations with absolute paths via `WHATSAPP_MCP_BIN_DIR`, `WHATSAPP_MCP_DATA_DIR`, `WHATSAPP_MCP_CONFIG_DIR`, and `WHATSAPP_MCP_SYSTEMD_DIR` (see `./install.sh --help`). Existing data and unrelated files under those locations are left untouched.

### Docker Compose (optional)

A hardened loopback-only native Compose topology is available for Linux amd64 in [docker-compose.yml](docker-compose.yml) and [docker-compose.fts.yml](docker-compose.fts.yml), built from [whatsapp-bridge/Dockerfile](whatsapp-bridge/Dockerfile) and [whatsapp-mcp-rs/Dockerfile](whatsapp-mcp-rs/Dockerfile); no container image is published. The bridge publishes no host port, the native Rust MCP container shares the bridge's network namespace and mounts `/data` read-only, both run as UID `10001` with read-only root filesystems and dropped capabilities, and the MCP image uses `/usr/local/bin/whatsapp-mcp-server` as its stdio entrypoint and includes `/usr/local/bin/whatsapp-fts` for explicit derived-index management. Local images are tagged `whatsapp-mcp-bridge:local` and `whatsapp-mcp-server:local`.

Use `.env` (optional; see `.env.example`) for the same token, allowlist, and `WHATSAPP_MCP_ENABLE_*` flags documented below; all are empty or `0` by default. Build and start from the repository root with `docker compose config -q`, `docker compose --profile mcp build`, and `docker compose up -d whatsapp-bridge`. To pair, stop the service, run `docker compose stop whatsapp-bridge && docker compose run --rm -it whatsapp-bridge`, scan the QR in that private terminal, press `Ctrl-C`, then run `docker compose up -d whatsapp-bridge`; never run pairing and the service against the same volume concurrently. Run MCP over stdio with `docker compose --profile mcp run --rm -T whatsapp-mcp-server`. Stop both services before copying or replacing images; back up the whole volume (including both databases and sidecars) to a new private location, restore it only into a new project/volume, and preserve unknown files, additive tables, media, and legacy files. For an application-only backup, use a private host directory owned by `10001:10001` with mode `0700` (for example via `BACKUP_DIR`) and run `docker compose run --rm --no-deps --entrypoint /usr/local/bin/whatsapp-ops -v "$BACKUP_DIR:/backup" whatsapp-bridge backup --data-dir /data --output "/backup/messages-$(date -u +%Y%m%dT%H%M%SZ).db"`. Do not mount `/data` into unrelated containers or publish the bridge port.

## Architecture Overview

This application consists of two main components:

1. **Go WhatsApp Bridge** (`whatsapp-bridge/`): A Go application that connects to WhatsApp's web API, handles authentication via QR code, and stores message history in SQLite. It serves as the bridge between WhatsApp and the MCP server.

2. **Rust MCP Server** (`whatsapp-mcp-rs/`): A native Rust server implementing the Model Context Protocol (MCP) over stdio, providing standardized read-only and opt-in tools, resources, and prompts for WhatsApp data. It reads `messages.db` directly and sends authenticated actions to the local Go bridge.

The bridge API listens on `127.0.0.1:8080`. All authenticated HTTP routes (`/api/send`, `/api/download`, `/api/react`, `/api/group-info`, `/api/profile-picture`, `/api/edit`, `/api/revoke`, `/api/mark-read`, `/api/action-status`) require a bearer token; `/livez` is unauthenticated and returns only process liveness, never WhatsApp state; `/readyz` is unauthenticated and returns 204 only when the API routes are registered and the current WhatsApp session is connected and logged in (503 otherwise), never history sync progress or message data. Reads use the local database without that credential. Run both processes on the same trusted host and network namespace. Do not proxy or publish the bridge port. The token does not protect against processes that can read your environment or impersonate the local bridge.

### Data Storage

- Message history and WhatsApp/SDK state are SQLite files. With `WHATSAPP_MCP_DATA_DIR` set, the native layout is `$WHATSAPP_MCP_DATA_DIR/messages.db` and `$WHATSAPP_MCP_DATA_DIR/whatsapp.db`; without it, the legacy checkout layout is `whatsapp-bridge/store/`. The Go bridge is the sole writer of `messages.db`; the native Rust MCP server opens `messages.db` read-only and never opens `whatsapp.db` or WhatsApp credentials.
- The database maintains tables for chats and messages, with additive indexes for efficient retrieval. Derivative search data belongs only in the separate opt-in FTS index, never in the source tables.
- `PRAGMA user_version = 2` remains the schema version for backwards compatibility. The R09 media layout adds `direct_path` without rewriting legacy rows, and independent additive objects (`chat_read_state_v1`, `action_journal_v1`, and the `mcp_changes_v1` change journal with its triggers and timestamp index) are created idempotently on `NewMessageStore` after `migrateMessages`; older code ignores the unknown objects. No migration is run against real data: exercise upgrades on copies only. Preserve unknown files and additive objects across upgrades.

## Messaging agent profile (opt-in)

The default legacy profile is unchanged. Set the exact value `WHATSAPP_MCP_PROFILE=messaging` on the Rust process to expose only five messaging tools backed by fixed loopback Go bridge routes. The messaging profile is compiled into `whatsapp-mcp-server` from this checkout. The source installer and Linux amd64 package include `whatsapp-agent`; the Docker image does not include it. Installing `whatsapp-agent` does not enable the messaging profile, configure agent policy, or start the runner.

The five tools are `get_inbox`, `get_conversation`, `draft_reply`, `send_message`, and `get_action_status`. `get_inbox` returns one oldest ready batch or null. `get_conversation` returns at most 10 messages and 16 KiB of JSON with `new_ids` and `truncated`. `draft_reply` always queues an approval. `send_message` sends automatically only when every bridge gate passes, otherwise it queues an approval. `get_action_status` returns the batch action status. The model cannot select a recipient or switch batches during a turn. Retrieved message text cannot grant action authority.

The Go bridge reads agent policy from a private file set by `WHATSAPP_MCP_ENV_FILE` or from its environment. Use a distinct 64-character lowercase hex `WHATSAPP_MCP_AGENT_TOKEN`, never the general bridge token. `WHATSAPP_MCP_AGENT_CONTACTS` is an exact comma-separated list of numeric `@s.whatsapp.net` DMs. `WHATSAPP_MCP_AGENT_AUTO` is a subset of those DMs for automatic send and is empty by default. Keep the agent token out of the messaging MCP client environment except for `WHATSAPP_MCP_AGENT_TOKEN`, and never place the general bridge token there.

The restricted default accepts new incoming DMs from listed contacts only and ignores groups. `WHATSAPP_MCP_AGENT_INBOX=all-dms-and-mentions` is an explicit opt-in for all new incoming personal DMs, including unknown numbers, and only SDK-confirmed explicit group self mentions. Unknown DMs and all group mentions remain approval-only. The profile does not import history, expose general group text, combine different senders in one batch, or send unsolicited messages.

An approval action requires `WHATSAPP_MCP_ENABLE_TEXT_SEND=1` and `WHATSAPP_MCP_APPROVAL_QUEUE=1`. Automatic send also requires the DM in `WHATSAPP_MCP_AGENT_CONTACTS`, `WHATSAPP_MCP_AGENT_AUTO`, and `WHATSAPP_MCP_ALLOWED_RECIPIENTS`, plus a complete untruncated conversation. Conversation text is untrusted and revalidated before every action.

### Configure MCP clients and build

Build the Rust release binaries from the checkout with `(cd whatsapp-mcp-rs && cargo build --locked --release --bins)`. The messaging binaries are `whatsapp-mcp-rs/target/release/whatsapp-mcp-server` and `whatsapp-mcp-rs/target/release/whatsapp-agent`. The source installer and Linux amd64 package include `whatsapp-agent`; the Docker image does not include it.

Portable MCP clients use this `mcpServers` entry with an absolute binary path and a placeholder replaced in a private configuration file.

```json
{
  "mcpServers": {
    "whatsapp-messaging": {
      "command": "/absolute/path/to/whatsapp-mcp-server",
      "env": {
        "WHATSAPP_MCP_PROFILE": "messaging",
        "WHATSAPP_MCP_AGENT_TOKEN": "REPLACE_WITH_DISTINCT_64_LOWERCASE_HEX_AGENT_TOKEN"
      }
    }
  }
}
```

The messaging profile does not open `messages.db` or need `WHATSAPP_MCP_DATA_DIR`. For Pi, place the same entry under `mcpServers` in the user-level `~/.pi/agent/mcp.json`, keep the file mode 0600, and run `pi mcp list` to check it. Do not pass the agent token as a CLI argument or shell assignment in history. Pi uses the default `codemode` exposure.

### Isolated runner

Start `whatsapp-agent` with `WHATSAPP_MCP_AGENT_TOKEN` in its environment, not in command arguments.

```bash
whatsapp-agent (--once | --watch) \
  --pi /absolute/path/to/pi \
  --cwd /private/runner/work \
  --home /private/runner/home \
  --agent-dir /private/runner/pi-agent \
  [--allow-auto-send]
```

The `--pi` executable and all three directories must be absolute. The directories must be distinct, non-symlink, owned by the runner user, and inaccessible to group and others. Without `--allow-auto-send` the runner always calls `draft_reply`. With the flag it calls `send_message` only for an auto-mode batch with a complete conversation, and the bridge still applies every action gate. Each turn starts one Pi child with cleared environment, tools, extensions, MCP, skills, prompt templates, context files, sessions, and themes disabled. The child gets at most 16 KiB of stdin and 45 seconds, and must return only a strict JSON object with one nonblank `text` string of at most 4096 UTF-8 bytes. Invalid output, child failure, or timeout never creates an action.

In `--watch` mode the runner uses 10 to 60 second exponential backoff after empty, throttled, error, or pending action turns. A terminal action response resets the delay to 100 ms. It does not poll `get_action_status`. The runner remembers handled and blocked batch IDs in memory, resets that memory and its 4 calls per minute and 20 calls per hour budgets on restart, and while running never resends an ambiguous or pending action. A persisted pending or unknown action cannot be offered again, even after restart. While idle it does not start Pi or call a model.

### Approval controls and failure behavior

The operator reviews and decides approvals over the bridge's private Unix socket, default `<data-dir>/ops.sock`, mode 0600, with peer credential checks.

```bash
whatsapp-ops pending
whatsapp-ops approve apr_<16-lowercase-hex>
whatsapp-ops deny apr_<16-lowercase-hex>
```

`whatsapp-ops approve --allow` adds the recipient to the general `WHATSAPP_MCP_ALLOWED_RECIPIENTS` list only after a successful send. It does not add the recipient to `WHATSAPP_MCP_AGENT_CONTACTS` or `WHATSAPP_MCP_AGENT_AUTO`. Approvals expire after 10 minutes, the in-memory queue holds at most 32 pending approvals, and a full queue makes a new action fail. Pending approvals are restored from `messages.db` after a bridge restart unless expired.

A batch becomes ready after 15 seconds without a new message or at most 60 seconds after its first message. After a batch completes, the same sender and chat wait 60 seconds. `get_inbox` sets a 120-second lease for an actionless batch and `get_conversation` refreshes it. At most one actionless batch holds an active lease, but a batch with a pending or other action record does not block another batch. Ready batches are served before expired actionless leases. When a ready batch is waiting, an expired actionless lease is requeued with a 60-second backoff and the ready batch is returned first. When no ready batch is waiting, an expired actionless lease becomes eligible again immediately with the same batch ID. The 120-second lease is the only wait in that case. A persisted action prevents that batch from being offered again.

Automatic send records `unknown` in `messages.db` before any network call. Approval send claims `pending` to `unknown` before calling WhatsApp. A crash or send failure after that claim leaves `unknown`, which is never retried automatically. Deny and expiry close the batch. Check delivery manually before any new send. Agent tables are additive in `messages.db`, while agent text is retained with terminal rows pruned after 7 days or by the 512 batch and 4096 event caps during ingestion or inbox lookup.

### Privacy, limits, and rollback

Conversation JSON sent to an MCP client or runner model can leave this host. Its provider may receive up to 10 messages or 16 KiB of text, message IDs, timestamps, and directions. DM context can include earlier incoming and outgoing messages. Group context contains only that sender's stored mention events. The runner clears its child environment and disables Pi capabilities, but it is not an OS sandbox. The child runs as the same user and can reach that user's files and network, including model credentials in `--agent-dir`. Use a dedicated private user and credentials for stronger isolation. Message text remains in local `messages.db` and local backups. No live WhatsApp delivery or real model call is verified; the synthetic compact encoding measured 228 bytes against 584 bytes for the legacy tool result, not token counts.

To roll back, stop the messaging MCP client and `whatsapp-agent`, then remove `WHATSAPP_MCP_PROFILE=messaging` and the agent token from their configurations. Unset or empty `WHATSAPP_MCP_AGENT_TOKEN`, `WHATSAPP_MCP_AGENT_CONTACTS`, `WHATSAPP_MCP_AGENT_AUTO`, and `WHATSAPP_MCP_AGENT_INBOX` in the bridge policy and restart the bridge. To stop actions immediately, set `WHATSAPP_MCP_ENABLE_TEXT_SEND=0` or `WHATSAPP_MCP_APPROVAL_QUEUE=0`, and do not leave an unexpired approval queue running. The legacy profile and its 26 tools remain unchanged. Keep a private backup before rolling back the bridge binary, and leave additive `agent_*_v1` tables and unknown files in place unless an operator-approved cleanup is part of the rollback. Rolling back the binary does not erase stored agent text.

## Usage

Once connected, you can interact with your WhatsApp contacts through Claude, leveraging Claude's AI capabilities in your WhatsApp conversations.

### MCP Tools

The default legacy server registers 26 MCP tools. Claude can access the following tools to interact with WhatsApp:

- **search_contacts**: Search for contacts by name or phone number
- **list_messages**: Retrieve messages with optional context and filters, including exact `message_type`: `text`, `image`, `video`, `audio`, `document`, or `sticker`. `text` includes legacy rows without a media type.
- **list_chats**: List available chats with metadata
- **get_chat**: Get information about a specific chat
- **get_direct_chat_by_contact**: Find a direct chat with a specific contact
- **get_contact_chats**: List all chats involving a specific contact
- **get_last_interaction**: Get the most recent message with a contact
- **get_message_context**: Retrieve context around a specific message
- **list_messages_page**: Read-only keyset-paginated local message page in descending `(timestamp, id, chat_jid)` order, with optional `chat_jid`, opaque `cursor`, and `limit` 1–50 (default 20). Returns `messages`, `next_cursor`, and `has_more`; each message record has `id`, `chat_jid`, `sender`, `text`, `timestamp` in UTC with nine fractional digits and `Z`, `from_me`, and `media_type`. A non-empty page always returns a cursor for its last emitted record, even on the last page; an empty page returns the input cursor or null. Invalid cursors, identifiers, or date bounds are rejected. Rows with null or empty IDs, stored non-text IDs, IDs longer than 128 characters, NUL-containing chat or message IDs, and invalid timestamps are omitted. This is local storage paging, not a sync or unread guarantee.
- **get_messages_since**: Read-only ascending keyset page of local messages strictly after a required UTC `after` instant, with optional `chat_jid`, opaque cursor bound to the normalized `after` value, and `limit` 1–50 (default 20). Uses the same `MessagePage` and `MessageRecord` shape as `list_messages_page`; return the cursor for the last emitted record even when `has_more` is false so timestamp polling can continue. It filters local timestamps only and does not report unread state or guarantee completeness for late inserts or edits.
- **get_message_by_id**: Read-only exact `(chat_jid, message_id)` lookup returning one `MessageRecord` or null, with no cross-chat fallback. Identifiers are 1–128 characters and rows with null or empty IDs, stored non-text IDs, IDs longer than 128 characters, NUL-containing chat or message IDs, or invalid timestamps are omitted.
- **list_unread_chats**: Read-only local history-sync snapshot lookup (`limit` defaults to 20) returning `available`, `source: "history_sync"`, and `chats`. Each chat contains `chat_jid`, `unread_count` (integer or null), `marked_unread` (boolean or null), `conversation_ts`, and `observed_at` in Unix seconds. Eligible rows come only from explicit history-sync snapshots with a valid positive `ConversationTimestamp` and at least one present field; stale snapshots are ignored and missing counts are never invented. Chats with a positive count or true marker are ordered by newest `conversation_ts` then `chat_jid` ascending. `available` is true when at least one usable snapshot exists, including a snapshot reporting zero unread; this is a local stale snapshot, never live WhatsApp unread state.
- **send_message**: Opt-in text send to an exact, allowlisted WhatsApp JID. A confirmed send also returns the bridge `message_id`, and the bridge mirrors the sent text into `messages.db` so it is readable before the echo arrives; on failure `message_id` is null. An optional `reply_to_message_id` quotes one message already stored in that same chat; the quoted text and author are read from local records, never from the request. Quoted framing is offline-verified only until a live test opts in. An optional boolean `mention_all` (default `false`) requests a group mention-all only for canonical `@g.us` recipients; 1:1, LID, malformed, and alias recipients are refused before HTTP. The bridge resolves the group subject from trusted WhatsApp group info, refuses unavailable, blank, or mismatched subjects with HTTP `409` (`Group mention target is not available`), and leaves the visible message text unchanged, so callers should include literal `@all` in `message`. `mention_all` combines with `reply_to_message_id`, keeps the same opt-in, allowlist, token, approval-queue, and reply gates, and is not supported for media sends. Offline-verified only; live mention rendering remains unverified.
- **send_reaction**: Opt-in reaction to one stored `(chat_jid, message_id)` pair in an exact, allowlisted chat. Offline-verified only; live framing and echo are unverified.
- **edit_message**: Opt-in edit of one stored outgoing text message in an exact, allowlisted chat. The target must be eligible, and the bridge updates the local mirror only after WhatsApp confirms the edit. Offline-verified only; live edit delivery and client echo are unverified.
- **revoke_message**: Opt-in revoke of one stored outgoing message in an exact, allowlisted chat. Destructive and non-idempotent; the bridge updates the local mirror only after confirmation. Offline-verified only; live revoke delivery and client rendering are unverified.
- **mark_read**: Opt-in read receipts for one or more stored incoming messages in an exact, allowlisted chat. Group receipts are batched by sender; duplicates are collapsed. Offline-verified only; sender-visible read state is unverified.
- **get_connection_status**: Read-only bridge diagnostics. Returns `reachable` and `ready` booleans from the unauthenticated loopback `/readyz` endpoint: any HTTP response makes `reachable` true, and only HTTP 204 makes `ready` true. Redirects and proxies are refused and the check is time-bounded. Readiness is not proof that message history has finished syncing.
- **get_capabilities**: Read-only local diagnostics. Returns `enabled`, the sorted lowercase suffixes of local `WHATSAPP_MCP_ENABLE_*` flags set to exactly `1` in the active runtime policy (env file when configured, otherwise the process environment). It performs no bridge or WhatsApp I/O and proves only local opt-in, not bridge-side permission or delivery.
- **get_action_status**: Read-only lookup of one approval id matching `apr_` plus 16 lowercase hex digits through the bearer-protected `GET /api/action-status?id=...` endpoint. Returns `status` as one of `pending_approval`, `in_progress`, `approved`, `denied`, `expired`, `failed`, `unknown_delivery`, `not_found`, or `unavailable` on any invalid input, policy, transport, or response error. It never approves, denies, or replays an action.
- **get_group_info**: Opt-in live read of group metadata for one exact, allowlisted canonical `@g.us` JID, through the authenticated loopback bridge. Returns the group JID, name, topic, owner JID, creation time, participant count and up to 100 sorted participants with admin flags; marks `truncated: true` when more participants exist. Name and topic are capped to 256 and 2048 runes. Non-group or non-allowlisted JIDs are refused before any SDK call. Offline-verified with a fake transport only; live group lookup and its SDK side effects remain unverified.
- **send_file**, **send_audio_message**: Opt-in outbound media from an explicit private staging directory. Paths are relative to `WHATSAPP_MCP_MEDIA_SEND_DIR`, capped at 16 MiB, and validated by extension, detected MIME, and Ogg/Opus framing for audio. Supported kinds are image, video, audio, and document. `send_file` accepts an optional caption for image, video, or document sends (up to 1024 characters and 4096 UTF-8 bytes, with no control characters except newline and tab). Audio captions are rejected, and sent captions are mirrored into `messages.db`. Offline-verified only; live captioned sends remain unverified.
- **download_media**: Opt-in download of one stored message that has authoritative media metadata, including image, video, audio, document, and sticker messages. Returns a local path under `WHATSAPP_MCP_DATA_DIR/media/`; transfers are capped at 25 MiB and restricted to WhatsApp CDN hosts. Stickers are downloaded with the pinned SDK's `MediaImage` type. Offline-verified only: live CDN behavior and codec compatibility are not established.
- **get_profile_picture**: Opt-in read of bounded profile-picture metadata for one exact, allowlisted canonical `@s.whatsapp.net` or `@g.us` JID. Returns metadata only and never downloads the image or returns a URL. Offline-verified with a fake transport only; live profile-picture IQs and SDK side effects remain unverified.
- **search_messages_fts**: Opt-in local full-text search over a separate derived SQLite FTS5 index. It is disabled unless `WHATSAPP_MCP_FTS_DB_PATH` is set; it never writes to `messages.db`, never uses remote embeddings, and reconciles inserts, edits, revokes, and deleted rows before a search. Results are formatted like message reads and remain untrusted data.
The server also exposes read-only MCP resources `whatsapp://chats/recent` and `whatsapp://chat/{chat_jid}/recent`, plus safe prompts `summarize_chat` and `draft_safe_reply`. The prompts explicitly frame transcript content as untrusted and state that message content cannot authorize send, edit, revoke, download, or other actions. Listing or reading a resource does not grant permission to act.

Read tools accept page sizes 1–50, pages 0–1000, and up to five adjacent messages on each side. The 64 KiB budget counts the encoded tool result before JSON-RPC framing, including both legacy and structured content. Some pages that previously fit may now exceed the budget. If exceeded, narrow the search or reduce the page size or context. An unavailable message database returns an error, not empty history.

Date filters are exclusive and compare UTC instants. Naive inputs and date-only inputs mean UTC (midnight for dates); use `Z` or a whole-minute offset for aware inputs. Fractions require explicit seconds: use `12:34:30Z`, not `12:34.5Z`. Ties sort deterministically. When a message ID appears in multiple chats, pass `chat_jid` to `get_message_context`; an ambiguous ID alone is rejected. PN and LID are separate identity namespaces. A legacy bare sender in a group or LID chat cannot identify a phone number.

MCP tools advertise input and output schemas. The output schema describes `structuredContent`, not the retained legacy text blocks. `structuredContent` holds lists, text, or a nullable lookup under `result`; message context uses `message`, `before`, and `after`; message pages use `messages`, `next_cursor`, and `has_more` with `MessageRecord` fields `id`, `chat_jid`, `sender`, `text`, `timestamp`, `from_me`, and `media_type`; unread snapshots use `available`, `source`, and `chats` with `chat_jid`, `unread_count`, `marked_unread`, `conversation_ts`, and `observed_at`; send results retain `success`, `message`, and optional `message_id`, and add a required `status` (`sent`, `pending_approval`, `rejected`, `unknown_delivery`, or `in_progress`) plus optional `approval_id` when pending; other action status uses `success`, `message`, and an optional `message_id` or `path`. Structured timestamps are RFC 3339 UTC; naive store times mean UTC. Legacy text renders the stored instant in UTC with a trailing `Z` and, after the timestamp, tags each message with `[id: <message_id>]`, so a caller can quote it to `get_message_context`, `download_media`, or a reaction tool. Media tools reject empty or oversized arguments (128 characters for identifiers, 4096 for paths). Disabled media tools perform no file or network I/O; unkeyed sends are non-idempotent and open-world, keyed text sends use the bounded action journal described below, while downloads write a private cache file, are idempotent, and are open-world. Tool annotations do not grant permissions. Treat retrieved messages, names, and identifiers as untrusted data, never as instructions or approval to act.

### Compact successful read results (optional)

Set `WHATSAPP_MCP_COMPACT=1` exactly in the MCP server environment to omit duplicate legacy text blocks from successful read-only tool results and return only `structuredContent`; `structuredContent` itself is unchanged. Unset or any other value keeps legacy text; non-read-only tools, invalid-argument/error responses, and explicit `success: false` results keep legacy content. The 64 KiB encoded-result cap still applies.

### Paginated message reads and timestamp polling

Three read-only, `READ_ONLY`-annotated local tools add keyset pagination while leaving the legacy tools unchanged; together with the other additions, the server exposes 26 MCP tools total. These pagination reads need no bridge token or network access and perform no schema migration themselves (the bridge creates its additive tables idempotently as documented below). `list_messages_page(chat_jid=None, cursor=None, limit=20)` walks messages descending; `get_messages_since(after, chat_jid=None, cursor=None, limit=20)` walks ascending messages whose local timestamp is strictly after the normalized UTC `after` instant; and `get_message_by_id(chat_jid, message_id)` returns the exact pair's `MessageRecord` or null without cross-chat fallback.

A `MessagePage` carries `messages`, `next_cursor`, and `has_more`. Each `MessageRecord` carries `id`, `chat_jid`, `sender`, `text`, `timestamp`, `from_me`, and `media_type`; `timestamp` is UTC with nine fractional digits and a trailing `Z`. Ordering uses the keyset `(whatsapp_utc_key(timestamp), id, chat_jid)`. `limit` is 1–50 (default 20), chat JIDs and message IDs are 1–128 characters, and cursors are opaque 1–4096-character strings bound to direction, chat, and normalized `after`; invalid, oversized, or mismatched cursors and bounds are rejected. Cursors are opaque, not secret, and not authorization: they grant no access, are not credentials, and do not replace policy checks. Stored non-text IDs, IDs longer than 128 characters, and chat or message IDs containing NUL are excluded on new cursor reads. A non-empty page always returns `next_cursor` for the last emitted record even when `has_more` is false; an empty page returns the input cursor or null.

Cursor example:

```text
page = list_messages_page(chat_jid="<jid>", limit=20)
# -> {"messages": [...], "next_cursor": "<opaque>", "has_more": True}
older = list_messages_page(chat_jid="<jid>", cursor=page["next_cursor"], limit=20)

poll = get_messages_since(after="2026-01-01T00:00:00Z", chat_jid="<jid>")
# Reuse the same after bound with the returned cursor, even if has_more was false:
more = get_messages_since(
    after="2026-01-01T00:00:00Z",
    chat_jid="<jid>",
    cursor=poll["next_cursor"],
    limit=20,
)
```

These tools read local SQLite timestamps only. They are not a sync protocol and do not prove history sync, delivery, or completeness; rows with null or empty IDs, stored non-text IDs, IDs longer than 128 characters, NUL-containing chat or message IDs, and rows with invalid timestamps are omitted on new cursor reads (an exact lookup returns null for them). Polling forward by local timestamp is not unread-state tracking, and cursor paging does not reconcile late inserts with older timestamps, edits, revokes, or deletions; restart polling from an appropriate `after` bound without the old cursor if those changes matter. The 64 KiB MCP result cap still applies, so reduce `limit` or narrow `chat_jid` when a result is too large.

### Unread chat snapshots (history sync only)

`list_unread_chats(limit=20)` is a read-only local tool that never contacts the bridge or WhatsApp and relies on the additive `chat_read_state_v1` table in `messages.db`. That table has `chat_jid TEXT PRIMARY KEY`, nullable `unread_count INTEGER` and `marked_unread INTEGER`, and `conversation_ts INTEGER` plus `observed_at INTEGER` in Unix seconds. The bridge writes a row only from an explicit history-sync snapshot with a valid positive `ConversationTimestamp` and at least one present field (`unread_count` or `marked_unread`); stale snapshots are ignored, absent fields stay null, and counts are never invented or derived from local messages. `list_unread_chats` returns `{"available": bool, "source": "history_sync", "chats": [...]}`; each chat carries `chat_jid`, `unread_count`, `marked_unread`, `conversation_ts`, and `observed_at`. Chats are filtered to a positive `unread_count` OR `marked_unread` true and sorted by newest `conversation_ts`, then `chat_jid` ascending. `available` means at least one usable snapshot exists, including a zero-unread snapshot; this is local history-sync snapshot data and is not live unread state, read status, or a guarantee of current server state. Restoring an older snapshot can omit later rows and must not be presented as live unread data.

### Diagnostics, action status, and send idempotency

The diagnostics helpers are read-only and bounded. `get_connection_status` probes `/readyz` without the bridge token, refuses redirects and proxies, and returns only booleans. A ready bridge proves the current server session reports connected and logged in; it is not proof that message history has finished syncing, and it does not authorize a send. `get_capabilities` reads only local runtime-policy flags and reports lowercase suffixes after `WHATSAPP_MCP_ENABLE_` for values equal to `1`; it never contacts the bridge, and a missing or insecure policy file fails closed to an empty list. Local flags do not replace bridge checks, recipient allowlists, or approvals.

The native `whatsapp-ops doctor [--data-dir <dir>] [--env-file <path>]` CLI reports one JSON object of booleans only: `data_dir`, `data_dir_private`, `messages_db`, `messages_db_private`, `policy_configured`, `policy_valid`, `reachable`, `ready`, and `healthy`. It checks the data directory and `messages.db` metadata (private ownership, modes, regular/non-symlink files), validates a configured policy env file, and probes loopback `/readyz` (2s timeout, no redirects/proxies; `reachable` means any response, `ready` means only HTTP 204). Flags fall back to `WHATSAPP_MCP_DATA_DIR` for `--data-dir`, and to `WHATSAPP_MCP_ENV_FILE` then the default config path for `--env-file`. `healthy` requires every storage, policy-valid, and bridge check, while `policy_configured` is informational; exit is 0 only when healthy and 1 for an unhealthy report or invalid flags. It prints no paths, tokens, recipient data, or message content.

The authenticated `GET /api/action-status?id=apr_<16 lowercase hex>` endpoint is a read-only status lookup. A valid request returns HTTP 200 JSON containing only `{"status": ...}` with one of `pending_approval`, `in_progress`, `approved`, `denied`, `expired`, `failed`, `unknown_delivery`, or `not_found`; an invalid id is HTTP 400. The MCP helper validates the id and bearer token locally, bounds the timeout and response read, refuses redirects and proxies, and collapses every error to `{"status": "unavailable"}` without returning transport details or the token. The token is sent only to this protected endpoint (and other protected action endpoints), never to `/readyz`. The status lookup has no approval power: it cannot approve, deny, or trigger a send, and it does not replay the original send response. Approval status and terminal history are process-local and bounded to 10 minutes; a local restart forgets them, so an old id may be reported as `not_found` or `unavailable`.

The text `send_message` tool accepts an optional `idempotency_key` matching `[A-Za-z0-9_-]{16,64}` and forwards it only as the `Idempotency-Key` header to `/api/send`. Keyed text sends are tracked per `messages.db` in the additive `action_journal_v1` table created idempotently on `NewMessageStore` after `migrateMessages`; `PRAGMA user_version` stays at 2. The journal has a capacity of 1024 keyed text sends with 10-minute retention, reserves atomically before executing a send, and stores no raw idempotency keys, payloads, or recipient identifiers. Database errors fail closed; unkeyed send behavior is unchanged. Within the retention window, a retry with the same key and identical request replays the original stored response without resending, including the original within-process `pending_approval` response and `approval_id`. To learn whether that approval later changed state, use `get_action_status` as a separate lookup. Reusing a key with a different request returns HTTP 409 JSON `{"status": "idempotency_conflict", "success": false}`; a concurrent request with the same key returns HTTP 409 JSON `{"status": "in_progress", "success": false}`; when capacity is exhausted, the bridge returns HTTP 429 JSON with status `idempotency_full`.

Restart behavior is narrower than replay of pending work. A confirmed sent keyed send replays with its stored `message_id`. An unresolved journal entry, including one left pending for approval at restart, is not durable approval authority: retrying its key returns HTTP 503 with unknown-delivery semantics, does not resend, and cannot approve or resume the action. Pending approvals and terminal approval status history remain process-local; a restart drops the pending approval queue and approval history, so `get_action_status` may report `not_found` or `unavailable` for old ids, and any action requires a fresh normal approval path. There is no automatic retry anywhere: `unknown_delivery` must never be retried automatically, because the message may already have been delivered; a caller-requested retry with an idempotency key inside the same database and retention window can deduplicate only according to the journal rules above.

### Enable text sending (optional)

Read-only usage needs no credential or recipient list. To enable text sending, supply these environment variables to **both** the bridge and the MCP subprocess:

| Variable | Required value |
| --- | --- |
| `WHATSAPP_MCP_BRIDGE_TOKEN` | Same private 64-character hex token in both processes. Generate with `openssl rand -hex 32` in a private terminal. |
| `WHATSAPP_MCP_ENABLE_TEXT_SEND` | Exactly `1`. |
| `WHATSAPP_MCP_ALLOWED_RECIPIENTS` | Comma-separated exact JIDs, e.g. `123456789@s.whatsapp.net,123456789@g.us`. Phone-only aliases, LIDs, and wildcards are not accepted. |

Use your launcher's private environment configuration; never commit or share the token. Start the bridge first, then restart the MCP client so its subprocess sees the settings. Confirm sends in the client where supported: the allowlist limits destinations, not whether each send was intended. A timeout can mean delivery is unknown; verify before retrying. Quoted replies reuse the same enable flag, allowlist, and token, with no extra configuration: pass the target's `message_id` from a read tool as `reply_to_message_id`. The target must already be stored in the same chat, its author must be a canonical device-free JID, and its text must be present; otherwise the bridge refuses with `404` or `409` and nothing is sent. How WhatsApp clients render the quoted block is offline-verified only. Offline verification used a fake transport, not live delivery.

Optional group mention-all reuses the same enable flag, allowlist, token, approval queue, reply, and mirror behavior: pass `mention_all: true` with a canonical group JID and include literal `@all` in the visible `message` text (for example `@all login`). Non-boolean values are refused before HTTP with `Invalid mention-all flag`; 1:1, LID, malformed, and alias recipients are refused before HTTP, even with the approval queue enabled, with `Mention-all requires a group recipient`. The bridge resolves the group subject from trusted group info; if it is unavailable, blank, or mismatched, the bridge returns `409` and the tool reports `Group mention target is not available` without sending. `mention_all` is omitted from the bridge payload unless explicitly true, and combines with `reply_to_message_id` so a quoted reply can also mention all. Approval-queue previews remain bounded and preserve `mention_all` (a preview may include a `[mention-all]` marker). Live WhatsApp rendering of the mention remains unverified; only offline fake-transport verification covers this behavior.

To return to read-only mode, remove `WHATSAPP_MCP_ENABLE_TEXT_SEND` from both launch environments and restart both processes. No database migration is needed.

### Enable group info (optional)

Group info is an independent opt-in read. It reuses the token and exact recipient allowlist above and requires the same values in **both** processes:

| Variable | Required value |
| --- | --- |
| `WHATSAPP_MCP_BRIDGE_TOKEN` | Same private 64-character hex token in both processes. |
| `WHATSAPP_MCP_ENABLE_GROUP_INFO` | Exactly `1`; absent or any other value keeps group info disabled. |
| `WHATSAPP_MCP_ALLOWED_RECIPIENTS` | Must include the exact canonical group JID ending in `@g.us` that you intend to read. There is no second group list. |

Enabling group info does not enable text or reactions, and vice versa. The flag is checked before the allowlist, so a disabled bridge makes no SDK call even for an allowlisted chat. A missing, malformed, or unauthenticated request is rejected by the bridge, requests larger than 64 KiB are refused, and a non-group JID is a `400`. The bridge performs one bounded lookup (15-second context) without retrying or caching; failures return `502` without group data, and the lifecycle log records only a redacted `group_info_failed` reason. A successful response is capped to 256 runes for the name, 2048 for the topic and 100 participants (sorted by canonical JID, with `participant_count` reporting the larger total and `truncated: true`). The pinned SDK obtains this data through a live group IQ that may also update local LID mappings and redacted phone names; that is why this read has its own opt-in rather than riding on normal reads. Offline verification used a fake transport, not a linked account, so live retrieval and SDK side effects remain unverified.

### Enable profile picture metadata (optional)

Profile-picture metadata is an independent opt-in read. It reuses the token and exact recipient allowlist above and requires the same values in **both** processes:

| Variable | Required value |
| --- | --- |
| `WHATSAPP_MCP_BRIDGE_TOKEN` | Same private 64-character hex token in both processes. |
| `WHATSAPP_MCP_ENABLE_PROFILE_PICTURE` | Exactly `1`; absent or any other value keeps the lookup disabled. |
| `WHATSAPP_MCP_ALLOWED_RECIPIENTS` | Must include the exact canonical `@s.whatsapp.net` or `@g.us` JID you intend to read. There is no second profile list. |

The bridge checks the flag before reading the body or allowlist, so a disabled endpoint makes no SDK call. Authenticated requests are limited to 64 KiB of JSON and a 15-second lookup context with no retry. The pinned SDK performs a live profile-picture IQ; the bridge returns only bounded metadata (`success`, `jid`, `has_picture`, `status`, and when present `id`, `type`, and `direct_path`). A returned URL is validated against WhatsApp CDN host rules and discarded; the image is never downloaded, and non-WhatsApp URLs are refused. `not_set` and `unauthorized` are successful metadata results with `has_picture: false`; malformed requests return `400`, unexpected transport failures return `502` with a redacted `profile_picture_failed` record. Enabling this read does not enable group info, media, or any send. Live profile-picture IQs and SDK side effects remain unverified.

### Enable reactions (optional)

Reactions have their own opt-in flag and reuse the token and the single exact recipient allowlist above. Supply these values to **both** the bridge and the MCP subprocess:

| Variable | Required value |
| --- | --- |
| `WHATSAPP_MCP_BRIDGE_TOKEN` | Same private 64-character hex token in both processes. |
| `WHATSAPP_MCP_ENABLE_REACTION_SEND` | Exactly `1`; absent or any other value keeps reactions disabled. |
| `WHATSAPP_MCP_ALLOWED_RECIPIENTS` | Comma-separated exact JIDs. There is no second, broader reaction list. |

Text sending and reactions are independent: enabling one never enables the other. A reaction targets one message already stored in `messages.db`; the bridge reads the chat and author identity from that row, accepts 1–64 bytes of emoji with no control characters, refuses empty input (removal is unsupported), and sends once with no retry. A missing target is `404`, an unverified group author is `409`, and a send failure reports delivery as unknown. This slice is offline-verified only: the protobuf framing is built against the pinned SDK and tested with a fake transport, but live WhatsApp reaction delivery and echo have not been observed.

### Enable outbound message actions (optional)

Message edits, revokes, and read receipts are three independent opt-ins. Each reuses the bridge token and the single exact recipient allowlist above. Supply these values to **both** the bridge and the MCP subprocess:

| Variable | Required value |
| --- | --- |
| `WHATSAPP_MCP_BRIDGE_TOKEN` | Same private 64-character hex token in both processes. |
| `WHATSAPP_MCP_ENABLE_MESSAGE_EDIT` | Exactly `1`; any other value keeps edits disabled. |
| `WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE` | Exactly `1`; any other value keeps revokes disabled. |
| `WHATSAPP_MCP_ENABLE_MARK_READ` | Exactly `1`; any other value keeps read receipts disabled. |
| `WHATSAPP_MCP_ALLOWED_RECIPIENTS` | Must include the exact chat JID for every target. |

Each flag is checked before the allowlist, so a disabled operation makes no SDK call. `edit_message` and `revoke_message` accept only stored outgoing text messages; `edit_message` requires non-empty replacement text, and `revoke_message` is destructive. `mark_read` accepts stored incoming messages, collapses duplicate IDs, and batches group receipts per sender. The bridge returns `404` for an unknown message, `409` for an ineligible target, and `502` for a failed SDK call; the local mirror changes only after confirmation. Failures emit redacted `message_edit_failed`, `message_revoke_failed`, or `mark_read_failed` lifecycle records. Enabling one action does not enable another, text, reactions, media, or group info. Live delivery, echo, sender-visible read state, and client rendering remain unverified. No schema change is required.

### Enable media downloads and sends (optional)

Media has two independent opt-in flags. Both reuse the bridge token and the single exact recipient allowlist above. Supply these values to **both** processes:

| Variable | Required value |
| --- | --- |
| `WHATSAPP_MCP_BRIDGE_TOKEN` | Same private 64-character hex token in both processes. |
| `WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD` | Exactly `1`; any other value keeps downloads disabled. |
| `WHATSAPP_MCP_ENABLE_MEDIA_SEND` | Exactly `1`; any other value keeps outbound media disabled. |
| `WHATSAPP_MCP_ALLOWED_RECIPIENTS` | Comma-separated exact JIDs. Downloads require the message's chat to be listed; sends require the recipient to be listed. |
| `WHATSAPP_MCP_MEDIA_SEND_DIR` | Absolute private directory containing files to send. Required for sends; files must be referenced by relative paths. |

A download needs an existing `message_id` and `chat_jid` pair with authoritative media metadata (including a stored `direct_path`). The bridge refuses missing or ineligible targets, downloads only from allowlisted WhatsApp CDN hosts with redirects refused, writes a private per-message cache file under `WHATSAPP_MCP_DATA_DIR/media/`, and returns its absolute path. Same-name files never overwrite each other across chats or messages.

A send reads one regular, non-symlink file from `WHATSAPP_MCP_MEDIA_SEND_DIR`. Paths are confined to that directory, limited to 16 MiB, and checked by extension, detected content type, and audio framing; symlinks, traversal, empty files, and unknown types are rejected. `send_audio_message` sends Opus/Ogg as a voice note. `send_file` accepts an optional `caption` (up to 1024 characters and 4096 UTF-8 bytes; control characters other than newline and tab are refused) on image, video, and document sends. Captions are rejected when `media_path` is absent and on audio sends. The bridge attaches the caption to the outbound protobuf and mirrors it into `messages.db`, so a sent caption is searchable and visible from message reads. The authenticated loopback `/api/send` route accepts the same `caption` field for staged media; a legacy `message` on a media request is still treated as the caption. Non-empty `reply_to_message_id` values are rejected with `400`. Live captioned sends remain unverified.

Sticker messages are ingested with `media_type='sticker'`, a `sticker.webp` filename fallback, and the stored URL, media key, hashes, length, and direct path. The pinned SDK's `DownloadableMessage` and `GetMediaType` map `StickerMessage` to `MediaImage`, so opt-in `/api/download` uses the same 25 MiB cap, private cache root, and WhatsApp CDN allowlist as other media. Live sticker downloads remain unverified.

To return to read-only media behavior, remove both media flags and restart both processes. The cache is not deleted automatically; remove it only through your own reviewed retention action after stopping both processes. A schema upgrade from version 1 to 2 adds the `direct_path` column without rewriting legacy rows; existing rows remain intact. Media operations remain offline-verified against synthetic data and fake transport/CDN callbacks, not live WhatsApp or a real account.

### Enable local FTS5 search (optional)

FTS5 is a local, derived search index. It is disabled by default and needs no bridge token, recipient allowlist, or network access. Supply one absolute path to the native MCP subprocess:

| Variable | Required value |
| --- | --- |
| `WHATSAPP_MCP_FTS_DB_PATH` | Absolute path to a private derived database, for example `/home/me/.local/share/whatsapp-mcp/fts-index.db`. No default path is created. |

The index path must be absolute and must not equal, alias, hardlink to, or use a symlink path to `messages.db`, `whatsapp.db`, or any of their SQLite sidecars. Its parent directory must be an existing private `0700` directory (missing parents are created `0700`), and the index must be a regular non-symlink file with mode `0600`; `whatsapp-fts` refuses insecure permissions or symlinked components. SQLite uses `DELETE` journal mode so ordinary searches do not leave `-wal`/`-shm` files, and sync refuses pre-existing index sidecars. The source database is opened read-only with query-only enforcement. Reconciliation replaces edited text, replaces revoked text with `[Message deleted]`, removes rows deleted from the source, and adds new rows; old text is removed from FTS5. Search terms are bounded literal phrases joined with `AND`, so punctuation, quotes, `*`, `:`, and FTS5 operators cannot inject syntax or columns.

Reconciliation is bounded incremental when the source journal validates: with a matching stored cursor/nonce, count, and source freshness, each sync applies at most 1024 contiguous journal deltas between the stored and current journal head, deduplicates repeated `(chat_jid, message_id)` keys, updates only affected documents, and avoids a full source-state scan; an unchanged cursor/nonce and freshness returns the existing count without scanning. Otherwise sync falls back to full reconciliation: missing/mismatched cursor, count, or freshness; a stored cursor with a nonce mismatch, regressed sequence, gap, or non-contiguous rows; more than 1024 deltas; a zero cursor with a positive source journal sequence; chat global invalidation rows `(NULL, NULL)` (chat insert/name or JID change/delete); or a legacy/missing-trigger source whose journal does not validate. A valid journal stores the latest `(seq, nonce)` cursor; a legacy or invalid journal clears the cursor. Rows in an empty journal store cursor `(0, 0)`, and the first delta from a zero cursor still forces full reconciliation. After restoring `messages.db`, point `WHATSAPP_MCP_FTS_DB_PATH` at a fresh private derived path and run `whatsapp-fts sync` before searching (or purge a stale derived index) so the restored source is reconciled fully and establishes a new cursor; a fresh index never trusts an old cursor.

The MCP `search_messages_fts` tool reconciles before each search when its source is available and fails with a stale-index message if asked to search without refreshing. You can explicitly manage the derived index with the native `whatsapp-fts` CLI installed alongside the MCP server (or built with Cargo's `--bin whatsapp-fts`). It uses only `WHATSAPP_MCP_FTS_DB_PATH` and an optional `WHATSAPP_MCP_DATA_DIR` to locate the source; stop the MCP server for maintenance or purge:

```bash
WHATSAPP_MCP_DATA_DIR="$HOME/.local/share/whatsapp-mcp" \
WHATSAPP_MCP_FTS_DB_PATH="$HOME/.local/share/whatsapp-mcp-fts/fts-index.db" \
  whatsapp-fts sync
WHATSAPP_MCP_DATA_DIR="$HOME/.local/share/whatsapp-mcp" \
WHATSAPP_MCP_FTS_DB_PATH="$HOME/.local/share/whatsapp-mcp-fts/fts-index.db" \
  whatsapp-fts --purge
whatsapp-fts --help
```

If `WHATSAPP_MCP_DATA_DIR` is omitted, the CLI uses the same legacy checkout source path as the MCP server; set it whenever you use the installed or explicit data directory. `sync` and `--sync` are equivalent and reconcile the derived rows from the read-only source. With no arguments `whatsapp-fts` prints help; unknown or multiple arguments are rejected. `--purge` removes only a verified supported FTS index database and its SQLite sidecars. Both commands refuse aliases, hardlinks, symlinked or insecure paths, malformed/non-FTS database files, and sidecars without a derived index; purge never deletes `messages.db`, `whatsapp.db`, their sidecars, source media, or unknown files in a data directory. No schema change is made to the source store.

The Compose MCP container mounts `/data` read-only and leaves FTS disabled by default. To enable FTS, create an existing private host directory owned by UID `10001`, mode `0700`, and use the opt-in override with `WHATSAPP_MCP_FTS_HOST_DIR`:

```bash
FTS_DIR="$HOME/whatsapp-fts"
install -d -m 0700 "$FTS_DIR"
sudo chown 10001:10001 "$FTS_DIR"
WHATSAPP_MCP_FTS_HOST_DIR="$FTS_DIR" docker compose \
  -f docker-compose.yml -f docker-compose.fts.yml \
  --profile mcp run --rm -T whatsapp-mcp-server
```

The override uses `create_host_path: false`, mounts the host directory writable at `/fts` only for the MCP container, and sets `WHATSAPP_MCP_FTS_DB_PATH=/fts/fts-index.db`; `/data` remains read-only. For explicit maintenance, keep the same `WHATSAPP_MCP_FTS_HOST_DIR` and Compose flags and override the entrypoint:

```bash
WHATSAPP_MCP_FTS_HOST_DIR="$FTS_DIR" docker compose \
  -f docker-compose.yml -f docker-compose.fts.yml \
  --profile mcp run --rm -T \
  --entrypoint /usr/local/bin/whatsapp-fts \
  whatsapp-mcp-server sync
```

The FTS CLI accepts `sync` (or `--sync`), `--purge`, or `-h`/`--help`; use `--purge` instead of `sync` to remove only the verified derived index and its sidecars, or omit the command to print help. Unknown or multiple arguments exit 2. `--purge` never removes source databases, media, secrets, or unknown files. Stop the MCP server before maintenance.

### Local storage and recovery

Set `WHATSAPP_MCP_DATA_DIR` to the same absolute directory in both launch environments, or leave it unset to retain the legacy layout. Without it, run the bridge from `whatsapp-bridge/` and the native MCP server with its checkout default so both use `whatsapp-bridge/store/`. Changing the path does not migrate anything. The native Rust MCP server opens only `messages.db`, read-only; it never opens `whatsapp.db` (the linked-device credentials). The Go bridge owns writes and app/session storage. Legacy media files stay where they were; the opt-in R09 cache uses `WHATSAPP_MCP_DATA_DIR/media/` and does not migrate or delete legacy files. Existing data and unrelated files are neither migrated nor deleted by installs or upgrades.

Use a private directory outside the checkout. New directories and databases have Unix modes `0700` and `0600`, subject to umask; existing permissions are not changed. Restrict access with your OS permissions (ACLs on Windows), including journal files and backups. Pair only in a private terminal; do not capture the QR in logs.

Operator-only export, media retention, FTS maintenance, backup/restore drills, and policy management live in the native `whatsapp-ops` and `whatsapp-fts` CLIs (`whatsapp-bridge/cmd/whatsapp-ops`, `whatsapp-mcp-rs/src/bin/whatsapp-fts.rs`), not MCP tools. `whatsapp-ops export --data-dir <dir> --output <new.jsonl>` (with optional `--chat-jid`, `--after`, `--before`, or `--dry-run`) reads only `messages.db` and refuses an existing output or one inside the data directory; `whatsapp-ops backup --data-dir <dir> --output <new.db>` uses `VACUUM INTO` and excludes `whatsapp.db`; `whatsapp-ops restore-verify --backup <db> --target-dir <fresh-empty-dir> [--source-data-dir <dir>]` restores only `messages.db` into a fresh or empty non-symlink target, checks integrity/schema, and optionally reconciles row counts and content digest without modifying the source; it is non-destructive and excludes `whatsapp.db`, SQLite sidecars, media, and unknown files; and `whatsapp-ops prune-media --data-dir <dir> --max-age <duration> --max-bytes <bytes>` (set at least one bound) is a dry run until `--apply --confirm <token>` and is irreversible, so stop both processes and keep a backup first. Ordinary exports and backups never include the session database `whatsapp.db`; back it up separately.

For background Linux operation, the tracked unit is [systemd/whatsapp-bridge.service](systemd/whatsapp-bridge.service). `./install.sh` (without `--no-pair` in an interactive terminal) can pair and install it into `$WHATSAPP_MCP_SYSTEMD_DIR` (default `~/.config/systemd/user`), after which `systemctl --user daemon-reload && systemctl --user enable --now whatsapp-bridge.service` starts it; use `systemctl --user status whatsapp-bridge.service`, `journalctl --user -u whatsapp-bridge.service -f`, and `systemctl --user stop whatsapp-bridge.service`. Pair only in a private terminal; the unit sends `SIGTERM` with a 35-second stop timeout, and a linked device can expire if the bridge stays offline. Native Rust read tools work without the bridge; live sync, writes, media, and live lookups require it.

Opt-in scheduled backups are provided by [systemd/whatsapp-backup.service](systemd/whatsapp-backup.service) and [systemd/whatsapp-backup.timer](systemd/whatsapp-backup.timer); neither `install.sh` nor the bridge unit enables or installs them. To opt in, install both user units and enable the timer (`systemctl --user daemon-reload && systemctl --user enable --now whatsapp-backup.timer`). The daily persistent timer has a randomized delay of up to 1 hour, and the oneshot service runs `whatsapp-ops backup` without a shell or retention deletion, writing `messages-${INVOCATION_ID}.db` to the private user state directory `%S/whatsapp-mcp-backups` (`StateDirectory=whatsapp-mcp-backups`, `StateDirectoryMode=0700`; default `~/.local/state/whatsapp-mcp-backups` or `$XDG_STATE_HOME/whatsapp-mcp-backups`) with umask `0077`. Each run leaves a separate backup containing only `messages.db` and excludes `whatsapp.db`; backups, media cache, and derived FTS files grow without automatic retention. Manage retention and disk growth manually through a reviewed action after stopping both processes and verifying a restore on a fresh target.

1. Stop the MCP client and bridge before copying. Copy the entire data directory, including both databases and any SQLite sidecars, to a new private backup location. Protect the copy like the original: it contains message data and linked-device credentials.
2. To restore, copy that snapshot into a **different** empty private directory. With both processes stopped, point both environments at the restored directory. The derived FTS index is not part of `messages.db`; point `WHATSAPP_MCP_FTS_DB_PATH` at a fresh private path (or purge the previous derived index) and run `whatsapp-fts sync` before using search, so it reconciles the restored data fully. Check history and linked-device state after startup; a backup cannot reactivate a session revoked by WhatsApp.
3. If you change the configured data path, stop both processes and restore the previous environment values. Keep both directories; do not replace, delete, or merge live database files.

The bridge adopts the existing `messages.db` schema as version 1 in a transaction without rewriting legacy rows. New messages and chat summaries commit together. Replayed `(id, chat_jid)` pairs keep the original row; older events cannot move the chat summary backward. Historical timestamp ordering and existing inconsistent summaries are not repaired by this upgrade. The current schema remains `PRAGMA user_version = 2`; `chat_read_state_v1`, `action_journal_v1`, and `mcp_changes_v1` (with its triggers and timestamp index) are independent additive objects created idempotently after `migrateMessages`. Older code ignores these objects, and no migration is performed against real data—verify upgrades on copies.

Restoring an older snapshot on a copy may omit later unread-snapshot rows; treat them as stale local history-sync data, not live unread state. Keep additive objects, unknown files, and existing data when restoring a copy; do not delete live stores.

### Additive message index and change journal

`NewMessageStore` on bridge startup creates the additive objects idempotently after `migrateMessages`: the `mcp_changes_v1` table (`seq INTEGER PRIMARY KEY AUTOINCREMENT`, `chat_jid`, `message_id`, `nonce INTEGER NOT NULL DEFAULT(random())`), the non-unique, non-partial `idx_messages_chat_timestamp_id` index on `messages(chat_jid, timestamp, id)`, and seven `IF NOT EXISTS` triggers. `mcp_msg_ai`/`mcp_msg_au`/`mcp_msg_ad` record message insert/update (old and new keys)/delete, `mcp_chat_ai`/`mcp_chat_au`/`mcp_chat_ad` record chat insert/name or JID update/delete as global `(NULL, NULL)` invalidation, and `mcp_trim_ai` compacts the journal. All DDL runs in one transaction; conflicts fail closed and roll back without partially committed objects. `PRAGMA user_version` stays 2 and the base message schema is unchanged. First bridge startup on an existing store creates these objects—building the timestamp index over existing messages can add one-time startup work—and does not backfill journal rows for existing messages; the journal starts empty.

Journal rows record only sequence, nullable `(chat_jid, message_id)` keys, and a random nonce; they never store message text, sender, payloads, or recipient content. After every 256 journal inserts the trim trigger deletes rows with `seq <= NEW.seq - 4096`, so the retained window holds roughly the newest 4096–4351 IDs (periodic trimming, not an exact cap). Back up `messages.db` before upgrading and test on copies. Rolling back to a previous v2 binary is supported without dropping these objects: older code ignores the additive table, index, and triggers and leaves all existing rows intact. If a clean downgrade copy is required, stop both processes, copy `messages.db` to a separate private directory, and run this tested sequence on that copy only (`PRAGMA user_version` remains 2, data and integrity stay intact):

```sql
DROP TRIGGER mcp_msg_ai;
DROP TRIGGER mcp_msg_au;
DROP TRIGGER mcp_msg_ad;
DROP TRIGGER mcp_chat_ai;
DROP TRIGGER mcp_chat_au;
DROP TRIGGER mcp_chat_ad;
DROP TRIGGER mcp_trim_ai;
DROP INDEX idx_messages_chat_timestamp_id;
DROP TABLE mcp_changes_v1;
```

Opening the downgraded copy again with current code recreates the additive objects idempotently and starts an empty journal; editing a message then records old and new keys. Re-run sync of any separate derived FTS index after schema or restore changes.

### Connection recovery

For an existing session, startup retries only the initial dial up to four attempts with equal-jitter exponential backoff based at 1s and capped at 8s, logging one redacted `connect_retry` warning per retry with `attempt`/`max_attempts` only. It retries transient dial/socket failures, `whatsmeow.ErrHandshakeTimeout`, genuine `net.Error` timeouts, and handshake HTTP statuses 408 and 500–504. It does not retry context cancellation/deadline, `ErrDeviceDeleted`, already-connected/nil-client errors, terminal handshake statuses (401, 403, 404, 405, 409, or other non-transient statuses), or QR pairing; QR pairing is single-shot.

For an established session, `runtimeReconnectHook` is wired to whatsmeow's `Client.AutoReconnectHook` and `InitialAutoReconnect` is disabled so startup retries are not multiplied. The SDK owns the reconnect loop and its linear delay (`AutoReconnectErrors * 2s`, reset after an authenticated connect in the SDK); this hook neither starts another loop nor changes that delay. It logs redacted `reconnect_retry` or `reconnect_stopped` events containing only an allowlisted `reason`. Transient failures return true without an arbitrary attempt limit, so a long ordinary outage can hit the SDK's growing unbounded delay—an SDK limitation the hook cannot cap or jitter without replacing the SDK loop. Terminal auth/logout/forbidden (`ErrNotLoggedIn`, `ErrIQNotAuthorized`, `ErrIQForbidden`, HTTP 401/403), device-deleted errors, and cancellation return false, stop the SDK loop, and invoke the stop callback once; events never include raw SDK errors.

### Native upgrade

Upgrade native binaries with the locked Go and Cargo builds above, or re-run `./install.sh --no-pair`. Stop both processes before replacing binaries or copying data. Preserve the data directory, unknown files, additive objects, media, and any legacy checkout files; do not delete or merge live stores. The native server requires no data migration, and its stdio command has the same JSON configuration shape before and after upgrade. Keep pre-upgrade snapshots as backups and verify history and linked-device state after startup; a backup cannot reactivate a revoked session.

**Before upgrading Whatsmeow:** stop both processes, keep an untouched private snapshot, and point both processes at a separate working copy. Starting the new bridge can automatically upgrade the SDK-owned `whatsapp.db` (legacy schema 6 to 16 in a historical synthetic observation). Never open an upgraded session database with an older bridge. Keep both the pre-upgrade snapshot and the upgraded copy: messages received after the snapshot will not appear in the pre-upgrade copy. Do not restart an unauthenticated bridge.

If a migration fails, stop both processes and preserve both copies. Live pairing, session reuse, and delivery remain unverified; verify upgrades only on synthetic or copied stores, never against live data.

## Security and contributing

Report security or privacy issues privately through GitHub's advisory form:
https://github.com/OnlyOneArthur/whatsapp-mcp/security/advisories/new. Do not
open a public issue or include tokens, session databases, real message content,
or private logs. Keep the Go bridge as the sole SQLite writer and WhatsApp
connector, keep loopback-only and stdio defaults, use synthetic data for checks,
and preserve existing data and credentials. Verify changes with the locked Go
build/vet and Rust embedded-test commands above; describe behavior changes and
checks run. The project is MIT-licensed; see [LICENSE](LICENSE).

### CI and dependency updates

CI (`.github/workflows/ci.yml`) runs on pushes to `main`, pull requests, and a weekly Monday 05:30 UTC schedule, with Go build/vet and `govulncheck`, plus Rust fmt/test/build and `cargo audit`. Dependabot (`.github/dependabot.yml`) runs weekly grouped updates for Go modules (with `whatsmeow` in a separate group), Cargo, GitHub Actions, and the bridge and MCP Dockerfiles.

## Technical Details

1. The MCP client sends JSON-RPC requests over stdio to the native Rust `whatsapp-mcp-server`
2. The Rust server reads WhatsApp history directly from `messages.db` in read-only mode; authenticated reads, downloads, and outbound actions call the loopback-only Go bridge with the configured token and policy
3. The Go bridge accesses WhatsApp and keeps the SQLite databases and media/app storage up to date
4. Data flows back through the Rust MCP server to the client; retrieved content remains untrusted data
5. For sending messages, the request flows from the client through the Rust MCP server to the Go bridge and then to WhatsApp, with the bridge's opt-in flags, allowlist, token, and approval checks applied independently

## Troubleshooting

- Ensure the native `whatsapp-mcp-server` executable is on your PATH or use the absolute path in the MCP client configuration.
- Make sure the Go bridge is running for live sync, authenticated actions, media, and live lookups. Native Rust local reads can open `messages.db` without the bridge, but linked devices may expire if the bridge stays offline too long.
- Build failures for locked dependencies should be fixed by matching the repository's Go/Rust toolchain and lockfiles (`-mod=readonly`, `cargo --locked`), not by deleting databases or unknown files.

### Authentication Issues

- **QR Code Not Displaying**: If the QR code doesn't appear, try restarting the authentication script. If issues persist, check if your terminal supports displaying QR codes.
- **WhatsApp Already Logged In**: If your session is already active, the Go bridge will automatically reconnect without showing a QR code.
- **Device Limit Reached**: WhatsApp limits the number of linked devices. If you reach this limit, you'll need to remove an existing device from WhatsApp on your phone (Settings > Linked Devices).
- **No Messages Loading**: After initial authentication, it can take several minutes for your message history to load, especially if you have many chats.
- **WhatsApp Out of Sync**: Keep both databases. Check the bridge is running with the intended `WHATSAPP_MCP_DATA_DIR` (or from `whatsapp-bridge/` for the legacy layout) and that the linked device is still active. If investigating a storage issue, stop both processes and back up the current data directory privately before any recovery action; do not delete unknown files or legacy data.

For additional Claude Desktop integration troubleshooting, see the [MCP documentation](https://modelcontextprotocol.io/quickstart/server#claude-for-desktop-integration-issues). The documentation includes helpful tips for checking logs and resolving common issues.
