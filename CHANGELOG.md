# Changelog

Notable changes to this unofficial fork. Entries describe repository state, not
a release schedule or support commitment. This project is not affiliated with
WhatsApp or Meta.

## Unreleased

### Added

- Opt-in outbound edit, revoke and read-receipt primitives. Each action has
  its own enable flag, reuses the bridge token and exact recipient allowlist,
  targets one stored row read in the bridge, and never accepts text, author or
  chat identity from the request path. Edits require 1–4096 bytes of UTF-8,
  revokes are one-way and refused on a second attempt, and group read receipts
  batch per author. A missing target is `404`, an ineligible target is `409`,
  and failures emit a redacted `message_edit_failed`, `message_revoke_failed`
  or `mark_read_failed` record. Edits and revokes update
  the local row only after confirmation; read receipts do not rewrite rows.
- Real Go-to-Python E2E coverage now includes these actions: valid edit,
  revoke and mark-read through the real HTTP routes, plus disabled, missing,
  ineligible, revoke-once and repeated-reaction assertions.

### Fixed

- Group read receipts now split message IDs by sender before calling the SDK,
  so a batch spanning two authors cannot mark the wrong user's messages.

## [0.1.1] - 2026-12-15

### Added

- Real Go-to-Python cross-language E2E coverage: an opt-in Go test starts an
  ephemeral loopback bridge with the real REST routes and SQLite store, seeds
  messages, edits, revokes, sent replies, mirroring, and reactions through the
  production paths, and invokes the Python reader and HTTP client against that
  same store and server. CI runs it explicitly with `WHATSAPP_MCP_RUN_E2E=1`.

### Fixed

- Bridge core hardening from the blind audit: a confirmed text send mirrors
  with a detached 5-second context even after the HTTP request is canceled;
  account identity accepts only canonical PN servers and never leaks an LID;
  unsupported events and empty history conversations skip chat-name lookups;
  failed group-name lookups no longer cache `Group <user>` as the stored name;
  stored timestamps are bounded to the RFC3339/Python-safe UTC range; the
  default store path is consistent from the repository root; shutdown timeout
  bounds now strictly exceed send plus mirror persistence; the session store
  container closes after disconnect; REST write and idle timeouts are bounded;
  and revoked messages are refused as both reply and reaction targets with
  `409`.
- Python and contract hardening: page, context, and search-query bounds are
  validated before SQLite access; blank message IDs are handled consistently;
  `send_message` distinguishes an unregistered-route `404` from a missing reply
  target; and reaction failures distinguish an ineligible target from an
  unverified identity. Go and Python share one Unicode emoji validator that
  rejects controls, unassigned code points, and disallowed format characters
  while allowing the ZWJ and emoji-tag sequences used by real emoji.

## [0.1.0] - 2026-12-15

### Added

- Optional quoted text replies: `POST /api/send` and `send_message` accept
  `reply_to_message_id`, naming one message already stored in the recipient
  chat. The bridge reads the quoted author and text from the store, refuses
  cross-chat or non-canonical targets (`404`/`409`), and sends a single
  `ExtendedTextMessage`. No new tool, environment variable, schema change, or
  dependency. Client rendering is offline-verified only.
- Inbound `ProtocolMessage` edits and revokes now update the stored row in
  place: an edit replaces the text, a revoke replaces it with
  `[Message deleted]`, and rows are never deleted. The target must match the
  event's chat and author; the embedded `Key.RemoteJID` is ignored, unresolved
  senders never match, and non-author revokes are refused because no
  authoritative group-admin state is stored locally. No schema change.
- `send_message` now returns the bridge `message_id` for a confirmed send, and
  the bridge mirrors that text into `messages.db` so a sent message is readable
  before WhatsApp echoes it back. Failures keep the previous `success`/`message`
  contract with a null `message_id`; a local mirror write that fails after
  delivery emits a redacted `store_failed` record instead of changing the
  result.
- Contributor and security policies, environment example, and issue and
  pull-request templates.
- Synthetic fixture coverage for storage, migration, authentication, and
  transport policy.
- Environment-based data directory selection and documented backup/restore and
  rollback paths.
- Typed output schemas and structured results for all 12 pre-existing stdio
  tools. Legacy text blocks remain available.
- `list_messages` accepts an exact message type filter.
- Selected bridge lifecycle events emit redacted JSON on stderr.
- Opt-in reactions end to end: authenticated `POST /api/react` on the bridge and
  a `send_reaction` stdio tool targeting one stored `(chat_jid, message_id)`
  pair through the shared exact allowlist. Offline-verified only; live framing
  and echo remain pending.
- A process-only loopback `GET`/`HEAD /livez` endpoint returns `204` with
  `Cache-Control: no-store` and `405` for other methods. It reports process
  liveness, not authenticated WhatsApp readiness.
- Reaction delivery failures emit a redacted `reaction_failed` lifecycle record
  on stderr, reusing the `send_failed` reason vocabulary, alongside the
  unchanged `502` HTTP response.

### Changed

- Read-only operation is the default. Text sending is opt-in and requires a
  bridge token plus an exact recipient allowlist.
- The Go bridge binds to loopback and requires bearer authentication on all
  authenticated HTTP routes (`/api/send`, `/api/download`, `/api/react`).
- File, audio, and download operations are disabled.
- Message reads use deterministic ordering, UTC date filters, and batched
  sender-name lookups. Duplicate message IDs require a chat JID for
  unambiguous context lookup.
- The bridge stores message and chat-summary timestamps as UTC instants, and
  legacy text renders them as `YYYY-MM-DD HH:MM:SSZ` instead of host-local
  clock time. Text output also names each message's ID (`[id: ...]`), which
  was previously visible only for media rows, so a caller holding a text
  result can quote the ID to `get_message_context` or a reaction tool.
- The bridge prints the QR code only to interactive stdout and limits the
  scan wait to three minutes after the connection call returns.
- Bridge startup retries only the initial dial: up to four attempts with
  equal-jitter backoff capped at 8 seconds, limited to transient failures, with
  the SDK's own initial reconnect disabled and one redacted `connect_retry`
  warning per attempt. QR pairing is not retried.
- `list_messages` batches neighbouring-context reads per page, with a preflight
  cap and per-target fallback above it. The read connection runs in autocommit,
  so a page cannot pin a bridge writer during the read.
- The 64 KiB tool-result budget counts both legacy and structured content.
  Requests that no longer fit can use smaller pages or less context.
- `SIGINT` and `SIGTERM` cancel startup work early, and shutdown drains
  in-flight loopback HTTP requests and admitted app callbacks before the
  socket is canceled and `Disconnect` is attempted.
- A terminal `StreamReplaced` event now emits a `stream_replaced` lifecycle
  warning and shuts the bridge down through the normal drain instead of
  leaving the loopback server running. A `LoggedOut` event emits `logged_out`
  with an allowlisted reason and does not stop the process, so the SDK can
  finish deleting the revoked session with the socket context.
- Bridge API routes are registered only after the startup socket check; until
  then they return `404`, and `/livez` is served throughout.
- `list_messages`, `list_chats` and `search_contacts` treat query text as a
  literal substring: `\`, `%` and `_` are escaped with `ESCAPE '\'`, so a
  user query cannot widen a filter.
- Malformed or unrepresentable stored timestamps fail closed through the
  generic store error instead of raising `TypeError`/`ValueError` or echoing
  the stored value; chat summaries report no last-message time instead of
  failing the read.
- CI installs Python 3.11 with `uv python install 3.11` before the offline
  lock check.
- `v0.1.0` platform scope is explicitly Linux amd64 only, verified locally and
  in hosted Linux CI. macOS and Windows remain out of scope and unverified.
- Go and Python dependencies are pinned by the checked-in module and lock files.

### Removed

- Unreachable media download helpers, the dead outbound media upload branch,
  and the dormant `analyzeOggOpus`/`placeholderWaveform` helpers in the Go
  bridge. `/api/download` and `/api/send` media paths still return `403`, and
  `extractMediaInfo` is unchanged.
- The unpackaged, unused `whatsapp-mcp-server/audio.py` helper.
