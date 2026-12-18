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
- Python 3.11+ (3.11 is the fixture baseline)
- An MCP client with stdio support, such as Claude Desktop or Cursor
- [uv](https://docs.astral.sh/uv/getting-started/installation/)

### Steps

1. **Clone this fork**

   Use this repository's clone URL, not the original upstream URL. Open the cloned project directory.

2. **Build and verify from the checkout**

   From the repository root, run these checks without connecting to WhatsApp:

   ```bash
   (cd whatsapp-bridge && CGO_ENABLED=1 go build -mod=readonly ./...)
   (cd whatsapp-mcp-server && uv sync --locked --no-build --python 3.11 &&
     uv run --locked --no-build --python 3.11 python smoke_test.py)
   ```

   The smoke test uses synthetic data. When you intend to connect a dedicated account, start the bridge in a private terminal:

   ```bash
   cd whatsapp-bridge
   CGO_ENABLED=1 go run -mod=readonly .
   ```

   On a fresh store, scan the QR code with the WhatsApp mobile app. QR output requires an interactive stdout; it is suppressed when piped or redirected. The bridge waits up to three minutes for a pairing result after the connection call returns. This does not bound the connection call or prove authenticated readiness. Do not capture or share the QR code. With an existing session, the bridge retries the initial dial up to four times with jittered backoff (1s up to 8s) and logs one redacted `connect_retry` warning per retry; a terminal handshake rejection such as 403 or 409 stops immediately, and QR pairing is not retried. See [local storage and recovery](#local-storage-and-recovery) before reusing a store.

3. **Connect to the MCP server**

   Copy the below json with the appropriate {{PATH}} values:

   ```json
   {
     "mcpServers": {
       "whatsapp": {
         "command": "{{PATH_TO_UV}}",
         "args": [
           "--directory",
           "{{PATH_TO_SRC}}/whatsapp-mcp/whatsapp-mcp-server",
           "run",
           "--locked",
           "--no-build",
           "--python",
           "3.11",
           "main.py"
         ]
       }
     }
   }
   ```

   For **Claude**, save this as `claude_desktop_config.json` in your Claude Desktop configuration directory at:

   ```
   ~/Library/Application Support/Claude/claude_desktop_config.json
   ```

   For **Cursor**, save this as `mcp.json` in your Cursor configuration directory at:

   ```
   ~/.cursor/mcp.json
   ```

4. **Restart the MCP client**

   Check that the client discovers the WhatsApp tools. The example configuration is not a GUI-client compatibility test.

### Compatibility

| Platform | Evidence and limits |
| --- | --- |
| Linux amd64 | Clean checkout build and synthetic stdio checks with Go 1.26.12, CGO, Python 3.11.16, and uv 0.13.10. |
| macOS | Build and launch unverified. A working C toolchain and CGO are required. |
| Windows | Build and launch unverified. A compatible C compiler and CGO are required. The shell examples above use POSIX syntax. |

The source checkout is the default install. `v0.1.0` targets Linux amd64 only, verified through local checkout, wheel and sdist synthetic checks and hosted GitHub Actions `ubuntu-latest` CI. macOS and Windows are out of scope for `v0.1.0` and remain unverified. Local Python wheel and source distribution builds were also verified on Linux amd64. Neither includes the Go bridge. No binary, container image, or Python package is published. The source-only [Docker packaging](docs/DOCKER.md) is not a published image and does not establish live pairing, delivery, or GUI-client compatibility.

### Local standalone install (optional)

To install `whatsapp-bridge`, `whatsapp-ops`, and `whatsapp-mcp-server` into `~/.local/` so they keep working even if this repository checkout is later deleted, run from the repository root:

```bash
./install.sh
```

This builds the Go binaries into `~/.local/bin/`, builds and installs the locked Python wheel into `~/.local/lib/whatsapp-mcp/venv`, symlinks `~/.local/bin/whatsapp-mcp-server`, and creates a private `0700` data directory at `~/.local/share/whatsapp-mcp` if absent (existing data is never overwritten).

In an interactive terminal, `./install.sh` then asks whether to pair a WhatsApp account now (`whatsapp-bridge --pair-only`). Answering `y` renders the QR code, waits for pairing to complete, exits pairing automatically, writes a private `0600` `~/.config/whatsapp-mcp/bridge.env` (if absent), enables and starts the background `systemd --user` `whatsapp-bridge.service`, and prints the MCP client JSON config snippet before returning your shell prompt. Pass `./install.sh --no-pair` (or answer `n`) to skip pairing and service setup.

Point your MCP client at the installed command:

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "/home/YOU/.local/bin/whatsapp-mcp-server",
      "env": {
        "WHATSAPP_MCP_DATA_DIR": "/home/YOU/.local/share/whatsapp-mcp",
        "WHATSAPP_MCP_ENV_FILE": "/home/YOU/.config/whatsapp-mcp/bridge.env"
      }
    }
  }
}
```

Setting `WHATSAPP_MCP_ENV_FILE` to the same private `0600` file used by `whatsapp-bridge.service` lets both processes pick up policy changes live without restarts. Manage capabilities, trusted contacts, and per-send approvals with `whatsapp-ops`:

```bash
whatsapp-ops policy enable full                 # enable all capabilities + approval queue
whatsapp-ops policy allow +628123456789         # auto-send to trusted contact
whatsapp-ops pending                            # list drafts awaiting approval
whatsapp-ops approve apr_<id> [--allow]         # send draft (optionally trust contact)
whatsapp-ops deny apr_<id>                      # discard draft
whatsapp-ops policy disable full                # return to read-only immediately
```

Override install locations with absolute paths via `WHATSAPP_MCP_BIN_DIR`, `WHATSAPP_MCP_VENV_DIR`, `WHATSAPP_MCP_DATA_DIR`, `WHATSAPP_MCP_CONFIG_DIR`, and `WHATSAPP_MCP_SYSTEMD_DIR` (see `./install.sh --help`).

### Optional local Python wheel

From `whatsapp-mcp-server/`, build the package, sync its locked dependencies
into a separate environment, and install without re-resolving those dependencies:

```bash
out="$(mktemp -d)"
uv build --no-sources --python 3.11 --out-dir "$out/dist"
UV_PROJECT_ENVIRONMENT="$out/venv" uv sync --locked --no-build --python 3.11
uv pip install --no-deps --python "$out/venv/bin/python" "$out"/dist/*.whl
uv run --locked --no-build --python 3.11 python smoke_test.py \
  --installed-python "$out/venv/bin/python"
```

For stdio, use either `$out/venv/bin/whatsapp-mcp-server` directly or that
environment’s absolute Python path as the client command with
`["-I", "-m", "whatsapp_mcp_server.main"]` as its arguments. Set
`WHATSAPP_MCP_DATA_DIR` to the bridge’s absolute data directory in the client’s
server environment. The installed server refuses missing or relative roots;
launching `main.py` from a checkout retains its existing fallback. Switching
launch methods does not move or modify your stores.

### Docker Compose (optional)

A hardened loopback-only Compose topology is available for Linux amd64. The
bridge publishes no host port, the MCP container shares the bridge's network
namespace, and both run read-only as UID `10001`. Local images are tagged `whatsapp-mcp-bridge:local` and `whatsapp-mcp-server:local`. See
[docs/DOCKER.md](docs/DOCKER.md) for the threat model, pairing, backup/restore
and the exact runtime checks performed. No container image is published.

## Architecture Overview

This application consists of two main components:

1. **Go WhatsApp Bridge** (`whatsapp-bridge/`): A Go application that connects to WhatsApp's web API, handles authentication via QR code, and stores message history in SQLite. It serves as the bridge between WhatsApp and the MCP server.

2. **Python MCP Server** (`whatsapp-mcp-server/`): A Python server implementing the Model Context Protocol (MCP), which provides standardized tools for Claude to interact with WhatsApp data and send/receive messages.

The bridge API listens on `127.0.0.1:8080`. All authenticated HTTP routes (`/api/send`, `/api/download`, `/api/react`, `/api/group-info`, `/api/profile-picture`, `/api/edit`, `/api/revoke`, `/api/mark-read`) require a bearer token; `/livez` is unauthenticated and returns only process liveness, never WhatsApp state. Reads use the local database without that credential. Run both processes on the same trusted host and network namespace. Do not proxy or publish the bridge port. The token does not protect against processes that can read your environment or impersonate the local bridge.

### Data Storage

- All message history is stored in a SQLite database within the `whatsapp-bridge/store/` directory
- The database maintains tables for chats and messages
- Messages are indexed for efficient searching and retrieval
- `PRAGMA user_version = 2` records the R09 media layout: `direct_path` is added without rewriting legacy rows, and older code ignores the column

## Usage

Once connected, you can interact with your WhatsApp contacts through Claude, leveraging Claude's AI capabilities in your WhatsApp conversations.

### MCP Tools

The server registers 19 MCP tools. Claude can access the following tools to interact with WhatsApp:

- **search_contacts**: Search for contacts by name or phone number
- **list_messages**: Retrieve messages with optional context and filters, including exact `message_type`: `text`, `image`, `video`, `audio`, `document`, or `sticker`. `text` includes legacy rows without a media type.
- **list_chats**: List available chats with metadata
- **get_chat**: Get information about a specific chat
- **get_direct_chat_by_contact**: Find a direct chat with a specific contact
- **get_contact_chats**: List all chats involving a specific contact
- **get_last_interaction**: Get the most recent message with a contact
- **get_message_context**: Retrieve context around a specific message
- **send_message**: Opt-in text send to an exact, allowlisted WhatsApp JID. A confirmed send also returns the bridge `message_id`, and the bridge mirrors the sent text into `messages.db` so it is readable before the echo arrives; on failure `message_id` is null. An optional `reply_to_message_id` quotes one message already stored in that same chat; the quoted text and author are read from local records, never from the request. Quoted framing is offline-verified only until a live test opts in. An optional boolean `mention_all` (default `false`) requests a group mention-all only for canonical `@g.us` recipients; 1:1, LID, malformed, and alias recipients are refused before HTTP. The bridge resolves the group subject from trusted WhatsApp group info, refuses unavailable, blank, or mismatched subjects with HTTP `409` (`Group mention target is not available`), and leaves the visible message text unchanged, so callers should include literal `@all` in `message`. `mention_all` combines with `reply_to_message_id`, keeps the same opt-in, allowlist, token, approval-queue, and reply gates, and is not supported for media sends. Offline-verified only; live mention rendering remains unverified.
- **send_reaction**: Opt-in reaction to one stored `(chat_jid, message_id)` pair in an exact, allowlisted chat. Offline-verified only; live framing and echo are unverified.
- **edit_message**: Opt-in edit of one stored outgoing text message in an exact, allowlisted chat. The target must be eligible, and the bridge updates the local mirror only after WhatsApp confirms the edit. Offline-verified only; live edit delivery and client echo are unverified.
- **revoke_message**: Opt-in revoke of one stored outgoing message in an exact, allowlisted chat. Destructive and non-idempotent; the bridge updates the local mirror only after confirmation. Offline-verified only; live revoke delivery and client rendering are unverified.
- **mark_read**: Opt-in read receipts for one or more stored incoming messages in an exact, allowlisted chat. Group receipts are batched by sender; duplicates are collapsed. Offline-verified only; sender-visible read state is unverified.
- **get_group_info**: Opt-in live read of group metadata for one exact, allowlisted canonical `@g.us` JID, through the authenticated loopback bridge. Returns the group JID, name, topic, owner JID, creation time, participant count and up to 100 sorted participants with admin flags; marks `truncated: true` when more participants exist. Name and topic are capped to 256 and 2048 runes. Non-group or non-allowlisted JIDs are refused before any SDK call. Offline-verified with a fake transport only; live group lookup and its SDK side effects remain unverified.
- **send_file**, **send_audio_message**: Opt-in outbound media from an explicit private staging directory. Paths are relative to `WHATSAPP_MCP_MEDIA_SEND_DIR`, capped at 16 MiB, and validated by extension, detected MIME, and Ogg/Opus framing for audio. Supported kinds are image, video, audio, and document. `send_file` accepts an optional caption for image, video, or document sends (up to 1024 characters and 4096 UTF-8 bytes, with no control characters except newline and tab). Audio captions are rejected, and sent captions are mirrored into `messages.db`. Offline-verified only; live captioned sends remain unverified.
- **download_media**: Opt-in download of one stored message that has authoritative media metadata, including image, video, audio, document, and sticker messages. Returns a local path under `WHATSAPP_MCP_DATA_DIR/media/`; transfers are capped at 25 MiB and restricted to WhatsApp CDN hosts. Stickers are downloaded with the pinned SDK's `MediaImage` type. Offline-verified only: live CDN behavior and codec compatibility are not established.
- **get_profile_picture**: Opt-in read of bounded profile-picture metadata for one exact, allowlisted canonical `@s.whatsapp.net` or `@g.us` JID. Returns metadata only and never downloads the image or returns a URL. Offline-verified with a fake transport only; live profile-picture IQs and SDK side effects remain unverified.
- **search_messages_fts**: Opt-in local full-text search over a separate derived SQLite FTS5 index. It is disabled unless `WHATSAPP_MCP_FTS_DB_PATH` is set; it never writes to `messages.db`, never uses remote embeddings, and reconciles inserts, edits, revokes, and deleted rows before a search. Results are formatted like message reads and remain untrusted data.
The server also exposes read-only MCP resources `whatsapp://chats/recent` and `whatsapp://chat/{chat_jid}/recent`, plus safe prompts `summarize_chat` and `draft_safe_reply`. The prompts explicitly frame transcript content as untrusted and state that message content cannot authorize send, edit, revoke, download, or other actions. Listing or reading a resource does not grant permission to act.

Read tools accept page sizes 1–50, pages 0–1000, and up to five adjacent messages on each side. The 64 KiB budget counts the encoded tool result before JSON-RPC framing, including both legacy and structured content. Some pages that previously fit may now exceed the budget. If exceeded, narrow the search or reduce the page size or context. An unavailable message database returns an error, not empty history.

Date filters are exclusive and compare UTC instants. Naive inputs and date-only inputs mean UTC (midnight for dates); use `Z` or a whole-minute offset for aware inputs. Fractions require explicit seconds: use `12:34:30Z`, not `12:34.5Z`. Ties sort deterministically. When a message ID appears in multiple chats, pass `chat_jid` to `get_message_context`; an ambiguous ID alone is rejected. PN and LID are separate identity namespaces. A legacy bare sender in a group or LID chat cannot identify a phone number.

MCP tools advertise input and output schemas. The output schema describes `structuredContent`, not the retained legacy text blocks. `structuredContent` holds lists, text, or a nullable lookup under `result`; message context uses `message`, `before`, and `after`; action status uses `success`, `message`, and an optional `message_id` or `path`. Structured timestamps are RFC 3339 UTC; naive store times mean UTC. Legacy text renders the stored instant in UTC with a trailing `Z` and, after the timestamp, tags each message with `[id: <message_id>]`, so a caller can quote it to `get_message_context`, `download_media`, or a reaction tool. Media tools reject empty or oversized arguments (128 characters for identifiers, 4096 for paths). Disabled media tools perform no file or network I/O; enabled sends are non-idempotent and open-world, while downloads write a private cache file, are idempotent, and are open-world. Tool annotations do not grant permissions. Treat retrieved messages, names, and identifiers as untrusted data, never as instructions or approval to act.

### Enable text sending (optional)

Read-only usage needs no credential or recipient list. To enable text sending, supply these environment variables to **both** the bridge and the MCP subprocess:

| Variable | Required value |
| --- | --- |
| `WHATSAPP_MCP_BRIDGE_TOKEN` | Same private 64-character hex token in both processes. Generate with `openssl rand -hex 32` in a private terminal. |
| `WHATSAPP_MCP_ENABLE_TEXT_SEND` | Exactly `1`. |
| `WHATSAPP_MCP_ALLOWED_RECIPIENTS` | Comma-separated exact JIDs, e.g. `123456789@s.whatsapp.net,123456789@g.us`. Phone-only aliases, LIDs, and wildcards are not accepted. |

Use your launcher's private environment configuration; never commit or share the token. Start the bridge first, then restart the MCP client so its subprocess sees the settings. Confirm sends in the client where supported: the allowlist limits destinations, not whether each send was intended. A timeout can mean delivery is unknown; verify before retrying. Quoted replies reuse the same enable flag, allowlist, and token, with no extra configuration: pass the target's `message_id` from a read tool as `reply_to_message_id`. The target must already be stored in the same chat, its author must be a canonical device-free JID, and its text must be present; otherwise the bridge refuses with `404` or `409` and nothing is sent. How WhatsApp clients render the quoted block is offline-verified only. The offline tests use a fake transport, not live delivery.

Optional group mention-all reuses the same enable flag, allowlist, token, approval queue, reply, and mirror behavior: pass `mention_all: true` with a canonical group JID and include literal `@all` in the visible `message` text (for example `@all login`). Non-boolean values are refused before HTTP with `Invalid mention-all flag`; 1:1, LID, malformed, and alias recipients are refused before HTTP, even with the approval queue enabled, with `Mention-all requires a group recipient`. The bridge resolves the group subject from trusted group info; if it is unavailable, blank, or mismatched, the bridge returns `409` and the tool reports `Group mention target is not available` without sending. `mention_all` is omitted from the bridge payload unless explicitly true, and combines with `reply_to_message_id` so a quoted reply can also mention all. Approval-queue previews remain bounded and preserve `mention_all` (a preview may include a `[mention-all]` marker). Live WhatsApp rendering of the mention remains unverified; only offline fake-transport checks cover this behavior.

To return to read-only mode, remove `WHATSAPP_MCP_ENABLE_TEXT_SEND` from both launch environments and restart both processes. No database migration is needed. If reverting to an earlier revision, stop both processes first and do not restart the legacy unauthenticated bridge.

### Enable group info (optional)

Group info is an independent opt-in read. It reuses the token and exact recipient allowlist above and requires the same values in **both** processes:

| Variable | Required value |
| --- | --- |
| `WHATSAPP_MCP_BRIDGE_TOKEN` | Same private 64-character hex token in both processes. |
| `WHATSAPP_MCP_ENABLE_GROUP_INFO` | Exactly `1`; absent or any other value keeps group info disabled. |
| `WHATSAPP_MCP_ALLOWED_RECIPIENTS` | Must include the exact canonical group JID ending in `@g.us` that you intend to read. There is no second group list. |

Enabling group info does not enable text or reactions, and vice versa. The flag is checked before the allowlist, so a disabled bridge makes no SDK call even for an allowlisted chat. A missing, malformed, or unauthenticated request is rejected by the bridge, requests larger than 64 KiB are refused, and a non-group JID is a `400`. The bridge performs one bounded lookup (15-second context) without retrying or caching; failures return `502` without group data, and the lifecycle log records only a redacted `group_info_failed` reason. A successful response is capped to 256 runes for the name, 2048 for the topic and 100 participants (sorted by canonical JID, with `participant_count` reporting the larger total and `truncated: true`). The pinned SDK obtains this data through a live group IQ that may also update local LID mappings and redacted phone names; that is why this read has its own opt-in rather than riding on normal reads. Offline tests use a fake transport, not a linked account, so live retrieval and SDK side effects remain unverified.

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

To return to read-only media behavior, remove both media flags and restart both processes. The cache is not deleted automatically; remove it only through your own reviewed retention action after stopping both processes. A schema upgrade from version 1 to 2 adds the `direct_path` column without rewriting legacy rows. Downgrading to an earlier revision does not remove the column, and earlier code ignores it. Media operations remain offline-verified: the Go/Python cross-language suite runs against a real SQLite store and loopback HTTP with fake transport and CDN callbacks, not live WhatsApp.

### Enable local FTS5 search (optional)

FTS5 is a local, derived search index. It is disabled by default and needs no bridge token, recipient allowlist, or network access. Supply one absolute path to the MCP subprocess:

| Variable | Required value |
| --- | --- |
| `WHATSAPP_MCP_FTS_DB_PATH` | Absolute path to a private derived database, for example `/home/me/.local/share/whatsapp-mcp/fts.db`. No default path is created. |

The path must not equal, alias, or use a symlink to `messages.db` or `whatsapp.db`. A newly created parent directory is `0700`, the index database is `0600`, and SQLite uses `DELETE` journal mode so ordinary searches do not leave `-wal`/`-shm` files. The source database is opened read-only. Reconciliation replaces edited text, replaces revoked text with `[Message deleted]`, removes rows deleted from the source, and adds new rows; old text is removed from FTS5. Search terms are bounded literal phrases joined with `AND`, so punctuation, quotes, `*`, `:`, and FTS5 operators cannot inject syntax or columns.

The tool performs reconciliation before each search. On 10,000 synthetic messages, the measured search-only FTS5 median was 0.566 ms versus 1.766 ms for the existing LIKE path; full reconciliation took 104.78 ms. See [R22_FTS5_BENCHMARK.md](whatsapp-mcp-server/docs/R22_FTS5_BENCHMARK.md) for methodology, query plans, and limits. The benchmark is synthetic and machine-specific.

To remove only the derived index after stopping the MCP server, run this from `whatsapp-mcp-server/` with the same environment:

```bash
uv run --locked --no-build python -m fts_index --purge
```

The purge removes `WHATSAPP_MCP_FTS_DB_PATH` and its SQLite sidecars only; it refuses aliases and never touches `messages.db` or `whatsapp.db`. No schema change is made to the source store.

The Compose MCP container mounts `/data` read-only. To enable FTS there, mount a separate writable volume owned by UID `10001` and set `WHATSAPP_MCP_FTS_DB_PATH` inside it; do not make the source store writable.

### Local storage and recovery

Set `WHATSAPP_MCP_DATA_DIR` to the same absolute directory in both launch environments, or leave it unset to retain the legacy layout. Without it, run the bridge from `whatsapp-bridge/` so both processes use `whatsapp-bridge/store/`. Changing the path does not migrate anything. Python opens only `messages.db`, read-only; it never opens `whatsapp.db` (the linked-device credentials). Legacy media files stay where they were; the opt-in R09 cache uses `WHATSAPP_MCP_DATA_DIR/media/` and does not migrate or delete legacy files.

Use a private directory outside the checkout. New directories and databases have Unix modes `0700` and `0600`, subject to umask; existing permissions are not changed. Restrict access with your OS permissions (ACLs on Windows), including journal files and backups. Pair only in a private terminal; do not capture the QR in logs.

Operator-only export, media retention, and restore-drill commands live in the Go CLI rather than MCP: see [operator data operations](docs/OPERATIONS.md). Ordinary exports and backups exclude the session database `whatsapp.db`; media pruning is explicit and never runs implicitly. For background Linux operation, a hardened systemd `--user` unit template, interactive QR pairing steps and install/start/stop/enable/log commands are in [background systemd operation](docs/OPERATIONS.md#background-systemd-user-operation). Python read tools work without the bridge; live sync, writes, media and live lookups require it, and linked devices can expire if it stays offline too long.

1. Stop the MCP client and bridge before copying. Copy the entire data directory, including both databases and any SQLite sidecars, to a new private backup location. Protect the copy like the original: it contains message data and linked-device credentials.
2. To restore, copy that snapshot into a **different** empty private directory. With both processes stopped, point both environments at the restored directory. Check history and linked-device state after startup; a backup cannot reactivate a session revoked by WhatsApp.
3. Roll back a path change by stopping both processes and restoring the previous environment values. Keep both directories; do not replace, delete, or merge live database files.

The bridge adopts the existing `messages.db` schema as version 1 in a transaction without rewriting legacy rows. New messages and chat summaries commit together. Replayed `(id, chat_jid)` pairs keep the original row; older events cannot move the chat summary backward. Historical timestamp ordering and existing inconsistent summaries are not repaired by this upgrade.

**Before upgrading Whatsmeow:** stop both processes, keep an untouched private snapshot, and point both processes at a separate working copy. Starting the new bridge can automatically upgrade the SDK-owned `whatsapp.db` (legacy schema 6 to 16 in the synthetic test). Never open an upgraded session database with the old bridge. To roll back, stop both processes, restore the prior authenticated build and Python lockfile, and point both processes at a fresh copy of the pre-upgrade snapshot. Keep the upgraded copy: messages received after the snapshot will not appear in the restored one. Do not restart the original unauthenticated bridge.

If either migration fails, stop both processes and preserve both copies. The tests cover a synthetic session store and stdio tool calls, not live pairing, session reuse, or delivery. See [R07 verification](docs/AUDIT.md#r07-dependency-upgrade-verification).

## Technical Details

1. Claude sends requests to the Python MCP server
2. The MCP server queries the Go bridge for WhatsApp data or directly to the SQLite database
3. The Go accesses the WhatsApp API and keeps the SQLite database up to date
4. Data flows back through the chain to Claude
5. When sending messages, the request flows from Claude through the MCP server to the Go bridge and to WhatsApp

## Troubleshooting

- If you encounter permission issues when running uv, you may need to add it to your PATH or use the full path to the executable.
- Make sure both the Go application and the Python server are running for the integration to work properly.

### Authentication Issues

- **QR Code Not Displaying**: If the QR code doesn't appear, try restarting the authentication script. If issues persist, check if your terminal supports displaying QR codes.
- **WhatsApp Already Logged In**: If your session is already active, the Go bridge will automatically reconnect without showing a QR code.
- **Device Limit Reached**: WhatsApp limits the number of linked devices. If you reach this limit, you'll need to remove an existing device from WhatsApp on your phone (Settings > Linked Devices).
- **No Messages Loading**: After initial authentication, it can take several minutes for your message history to load, especially if you have many chats.
- **WhatsApp Out of Sync**: Keep both databases. Check the bridge is running from `whatsapp-bridge/` and that the linked device is still active. If investigating a storage issue, stop both processes and back up `whatsapp-bridge/store/` privately before any recovery action.

For additional Claude Desktop integration troubleshooting, see the [MCP documentation](https://modelcontextprotocol.io/quickstart/server#claude-for-desktop-integration-issues). The documentation includes helpful tips for checking logs and resolving common issues.
