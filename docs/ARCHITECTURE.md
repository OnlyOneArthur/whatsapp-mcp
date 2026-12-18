# Architecture

**Proposal:** Keep Go for WhatsApp connectivity and writes, Python for MCP and read queries. Harden the boundaries and measure the actual bottlenecks before reconsidering the split. No implementation decision is approved by this document.

## Current system

```text
WhatsApp linked-device service
              |
              | whatsmeow: pairing, events, history, media, sending
              v
          Go bridge
          /   |   \
  session DB  |   messages DB
              |                 |
    loopback HTTP POST          | direct SQLite reads
              |                 |
              +------ Python MCP server
                            |
                      stdio JSON-RPC
                            |
                         MCP client
```

| Component | Responsibility and contract today |
| --- | --- |
| [Go bridge](../whatsapp-bridge/main.go) | Owns the linked-device session, QR pairing, live/history ingestion and SQLite writes. On `127.0.0.1:8080`, `/api/send`, `/api/react`, `/api/group-info`, `/api/profile-picture`, `/api/download`, `/api/edit`, `/api/revoke` and `/api/mark-read` require a bearer token; unauthenticated `/livez` returns empty `204` process liveness only. `/api/send` permits opt-in text to exact allowlisted JIDs, answers a confirmed send with the SDK `message_id`, mirrors the sent text into `messages.db` so the row is readable before the echo, and accepts an optional `reply_to_message_id` that quotes a row already stored in the same chat, with the quoted author and text read from the store; `/api/send` also accepts an optional `mention_all` boolean for canonical group JIDs only, resolving the trusted group subject for `ContextInfo.GroupMentions`, refusing non-group recipients, and combining with `reply_to_message_id`; `/api/react` permits opt-in reactions to one stored `(chat_jid, message_id)` pair in an exact allowlisted chat; `/api/group-info` permits an opt-in live group metadata/participant read for one exact allowlisted canonical `@g.us` JID; `/api/profile-picture` permits an opt-in metadata-only profile-picture lookup for one exact allowlisted canonical `@s.whatsapp.net` or `@g.us` JID, validates and discards returned URLs, and never downloads the image; staged `/api/send` media accepts a bounded optional `caption` for image, video, and document uploads and rejects captions for audio; `/api/download` and staged `/api/send` media are opt-in, token-gated, and bounded to allowlisted CDN hosts and rooted local paths; media URLs are parsed as HTTPS with no userinfo and the default or `443` port, downloads run under a 25-second deadline, and media sends reject quoted replies rather than ignore them. `/api/edit`, `/api/revoke` and `/api/mark-read` each have an independent opt-in flag, accept only eligible stored messages in an exact allowlisted chat, and change the local mirror only after SDK confirmation. |
| WhatsApp session store | `store/whatsapp.db`, schema owned by `whatsmeow`; linked-device identity and cryptographic credentials. Python does not need access. Preserve independently of rebuildable data. |
| App message store | `store/messages.db`, Go creates `chats` and `messages`; Python joins them. A chat is keyed by JID; a message by `(id, chat_jid)`. Rows include content, identity, timestamps, media metadata, and an optional authoritative `direct_path`. `PRAGMA user_version = 2` marks the layout; the upgrade adds `direct_path` without rewriting legacy rows, and downgrade leaves the ignored column in place. New messages and chat summaries commit together; duplicate keys preserve the first row. Existing cached files are left untouched; the opt-in media cache lives under `WHATSAPP_MCP_DATA_DIR/media/`. |
| [Python MCP server](../whatsapp-mcp-server/main.py) | FastMCP over stdio. [Read helpers](../whatsapp-mcp-server/whatsapp.py) use direct SQLite. Sends are off by default. Enabled text sends require an exact recipient allowlist and authenticated loopback HTTP. Media downloads and staged sends are separate opt-ins with exact recipient policy; disabled media tools perform no file or network I/O. Group info, profile-picture metadata, edits, revokes and read receipts are separate opt-ins and reuse the same token and exact allowlist. Optional local FTS5 search reads a separate derived database, and read-only resources and safe prompts expose recent-message context without granting action authority. The download tool is not read-only because it writes a private cache file, but it is idempotent and open-world. |
| MCP client | Owns stdio subprocess lifecycle and user-facing confirmation UX. Model instructions and client hints do not constitute authorization at the server. |

Stdio tools (19): `search_contacts`, `list_messages`, `list_chats`, `get_chat`, `get_direct_chat_by_contact`, `get_contact_chats`, `get_last_interaction`, `get_message_context`, `send_message`, `send_reaction`, `get_group_info`, `get_profile_picture`, `send_file`, `send_audio_message`, `download_media`, `edit_message`, `revoke_message`, `mark_read`, `search_messages_fts`. The server also exposes read-only resources `whatsapp://chats/recent` and `whatsapp://chat/{chat_jid}/recent`, plus safe prompts `summarize_chat` and `draft_safe_reply`. No Streamable HTTP or per-send confirmation is implemented. Both processes accept the same absolute `WHATSAPP_MCP_DATA_DIR`. If unset, Go uses `store/` relative to its working directory and Python resolves the DB relative to its source. The [audit](AUDIT.md) records the pre-hardening baseline; see [configuration](../README.md#enable-text-sending-optional) for current policy.

## Media captions and stickers (R14)

Outbound staged media accepts an optional `caption` for image, video, and
document sends. The bridge validates UTF-8, a 1024-rune/4096-byte bound, and
control characters (only newline and tab are allowed), rejects captions on
audio and caption-only requests without `media_path`, attaches the caption to
the matching protobuf message, and persists it as the mirrored message content.
The same field is available on authenticated `POST /api/send`; existing media
callers that put text in `message` retain legacy behavior.

Incoming `StickerMessage` values are stored with `media_type="sticker"`, a
`sticker.webp` filename fallback, and the same authoritative URL, media key,
hashes, length, and direct path as other media. The pinned SDK implements
`DownloadableMessage` for `*waE2E.StickerMessage` and maps it to
`whatsmeow.MediaImage` in `GetMediaType`; `mediaTypeForDownload` mirrors that
mapping, so opt-in `/api/download` keeps the 25 MiB cap, private `os.OpenRoot`
cache, and WhatsApp CDN allowlist. Live captioned sends and sticker downloads
remain unverified until an opt-in live check.

## Profile picture metadata (R14)

`POST /api/profile-picture` is an independent opt-in read guarded by
`WHATSAPP_MCP_ENABLE_PROFILE_PICTURE=1`, the shared token, exact recipient
allowlist, drain gate, 64 KiB body cap, 15-second timeout, and no retries. The
disabled check runs before request decoding or allowlist evaluation. It accepts
only canonical device-free `@s.whatsapp.net` and `@g.us` JIDs. The transport
seam calls the pinned SDK's `GetProfilePictureInfo` with `Preview` and maps
`ErrProfilePictureNotSet` and `ErrProfilePictureUnauthorized` to successful
metadata results with `has_picture: false`; unexpected failures return `502`
with a redacted `profile_picture_failed` lifecycle record. Returned URLs must
pass WhatsApp CDN validation and are discarded, and returned direct paths must
pass `validMediaDirectPath`; the bridge never downloads or returns the image
URL. The `get_profile_picture` tool applies the same local gates and returns
bounded metadata only. Live profile-picture IQs and SDK side effects remain
unverified.

## Group info (R15)

Group metadata is a live read, not a cached lookup, so it has its own opt-in
(`WHATSAPP_MCP_ENABLE_GROUP_INFO=1`) in addition to the shared bridge token and
exact recipient allowlist. The pinned SDK obtains group participants through a
group IQ in namespace `w:g2`, which can also persist LID mappings and redacted
phone names; that side effect is why normal read-only operation does not expose
it. `POST /api/group-info` is registered after the startup socket check and
behind the same drain gate, token authentication and POST-only protection as
the other write routes. The feature flag is checked before the allowlist, so a
disabled bridge makes no SDK call even for an allowlisted chat. Requests are
limited to 64 KiB of JSON and the lookup runs under a 15-second context; body,
allowlist and canonical `@g.us` validation happen before the SDK call. A lookup
failure or timeout returns `502` with no group fields and emits a redacted
`group_info_failed` record (fixed reason code, never the JID, name or topic).

A successful view returns the canonical JID, group name, topic, owner JID
(preferring PN, falling back to LID), RFC 3339 creation time, participant count
and at most 100 participants sorted by canonical JID, with admin flags preserved
and `truncated: true` when the source had more. Text is bounded to 256 runes for
the name and 2048 for the topic on a UTF-8 boundary. The MCP tool
`get_group_info` validates the same local flag, allowlist and token before the
loopback request, bounds the response to 64 KiB, validates the returned JID and
field types, and returns at most 100 participants. Tests use a fake SDK
function and the real loopback route; live group retrieval, participant/admin
semantics and SDK side effects are not verified against a linked account.

## Container packaging (R17)

The source-only [Docker and Compose packaging](DOCKER.md) keeps the bridge bound
to `127.0.0.1:8080` with no published host ports. The MCP container shares the
bridge's network namespace (`network_mode: service:whatsapp-bridge`) rather than
moving the bridge to `0.0.0.0`; both run read-only as UID `10001`, with a named
private volume only on the bridge. Local image tags are
`whatsapp-mcp-bridge:local` and `whatsapp-mcp-server:local`; the healthcheck
helper is built with `CGO_ENABLED=0`. This changes packaging, not the trust
boundary: MCP still uses stdio JSON-RPC and the bridge still owns WhatsApp
connectivity and writes.

## Inbound edits and revokes

Live ingestion treats `ProtocolMessage_MESSAGE_EDIT` and `ProtocolMessage_REVOKE`
as in-place mutations of a row that already exists: an edit replaces `content`,
a revoke replaces it with `[Message deleted]`, and no row is ever deleted. The
target must match the event's own chat (`MessageInfo.Chat`) and author (the
resolved sender plus `is_from_me`); `ProtocolMessage.Key.RemoteJID` is
sender-controlled and never selects a row, so a spoofed key cannot reach another
chat. Unresolved senders (`unknown`) never match, and a mutation from a different
number is refused even for a group admin, because the local store holds no
authoritative admin state. An edit without text, an unknown target id and a
view-once or ephemeral wrapper are all no-ops. Inbound edits and revokes do not change the schema; R09 already moved `user_version` to 2 for `direct_path`.

## Outbound message actions (R13)

Three independent opt-ins add authenticated loopback actions. Each route is
registered after the startup socket check and behind the same drain gate,
token authentication and POST-only protection as the other write routes:

- `POST /api/edit` accepts one stored outgoing text message and non-empty
  replacement text. Only the message author may edit; `404` means unknown,
  `409` means ineligible.
- `POST /api/revoke` accepts one stored outgoing message. It is destructive and
  non-idempotent; a second revoke of the same target is refused.
- `POST /api/mark-read` accepts stored incoming messages in one chat, collapses
  duplicate IDs, and batches group receipts per sender.

Flags are checked before the allowlist, so a disabled bridge makes no SDK call.
The local mirror changes only after WhatsApp confirms the action. Failures emit
redacted `message_edit_failed`, `message_revoke_failed` or `mark_read_failed`
lifecycle records containing a fixed reason code, never message text. The MCP
tools `edit_message`, `revoke_message` and `mark_read` validate the same local
flags, allowlist and token before the request. Tests use a fake SDK transport
and real loopback routes; live delivery, echo, sender-visible read state and
client rendering are unverified. No schema or dependency change.

## Quoted replies (R13 slice)

`POST /api/send` accepts an optional `reply_to_message_id`. Omitted or empty
keeps the plain `Conversation` message byte-for-byte. A malformed token, a
target outside the recipient chat, a non-canonical or device-suffixed author,
or a row without text is refused before any send (`400`, `404`, `409`); the
bridge returns generic messages and never echoes stored content back. A valid
reply sends one `ExtendedTextMessage` with `StanzaID` set to the stored id,
`Participant` set to the stored author, and the stored text (bounded to 4096
bytes on a rune boundary) as `QuotedMessage.Conversation`. The send stays
single-attempt with no retry, and a refusal or SDK failure happens before any
WhatsApp I/O. Client rendering of the quoted block is offline-verified only.

## Group mention-all (R13 slice)

`POST /api/send` and MCP `send_message` accept an optional boolean `mention_all`
(default `false`). It is valid only for canonical `@g.us` JIDs and is never
accepted with `media_path` (`400`). Non-boolean values are refused (`Invalid mention-all flag`), and 1:1,
LID, malformed, or aliased recipients are refused before any HTTP request or
approval queueing with `Mention-all requires a group recipient` (bridge HTTP
`400` when called directly). The bridge resolves the
group subject from trusted whatsmeow group info and verifies the JID and
subject; unavailable, blank, or mismatched subjects return `409`
`Group mention target is not available` without sending. A valid send uses one
`ExtendedTextMessage` with `ContextInfo.GroupMentions` entries of
`{GroupJID, GroupSubject}`; when combined with `reply_to_message_id`, the quoted
`ContextInfo` fields are preserved alongside the mentions. The local mirror
still stores only the visible message text (for example `@all login`), and
callers include literal `@all` in the text. The same bearer token, exact
allowlist, approval queue, reply-target validation, and loopback rules apply;
approval previews remain bounded and may include a `[mention-all]` marker while
preserving the flag. Verification uses synthetic fixtures and a fake transport
only; live WhatsApp mention rendering and delivery remain unverified.

## Local FTS5 and MCP resources (R22)

`search_messages_fts` is an independent opt-in that is disabled unless
`WHATSAPP_MCP_FTS_DB_PATH` names an absolute private derived path. It opens the
source `messages.db` read-only, reconciles inserts, edits, revokes and deleted
rows before searching, and stores only a local SQLite FTS5 index. The path may
not alias or use a symlink to `messages.db` or `whatsapp.db`; created parents are
`0700`, the index is `0600`, and `DELETE` journal mode avoids persistent WAL
sidecars. Queries are bounded literal terms joined with `AND`, so punctuation
and FTS5 operators cannot inject syntax or columns. `whatsapp-ops prune-media`
and `whatsapp-ops export` are separate operator-only Go CLI commands; they are not
MCP tools. `fts_index --purge` removes only the derived FTS database and its
SQLite sidecars. Benchmarks are synthetic and machine-specific; see
[R22_FTS5_BENCHMARK.md](../whatsapp-mcp-server/docs/R22_FTS5_BENCHMARK.md).
Read-only resources and the two safe prompts frame message content as untrusted
and cannot authorize an action.

## Operator data operations (R20)

`whatsapp-bridge/cmd/whatsapp-ops` is an operator-only Go CLI, not exposed by
the bridge HTTP API or MCP. `export` reads messages read-only and writes JSONL
atomically outside the data directory; `prune-media` defaults to a dry run and
requires a matching confirmation token before deleting rooted media-cache files;
`backup` uses `VACUUM INTO` and excludes `whatsapp.db`; `restore-verify` performs
a non-destructive integrity and count drill against a fresh target. No command
has a scheduler or implicit retention purge. Offline tests cover parity,
confirmation, alias/traversal rejection and session exclusion; a real operator
data restore and live WhatsApp session recovery remain unverified.

## Connection lifecycle (R08)

Whatsmeow owns the socket, authentication, QR rotation, keepalive recovery and
reconnect of established sessions. The bridge owns startup policy, QR display,
loopback HTTP, its app store and process shutdown. Bridge startup retries only
the initial dial of an existing session: at most four attempts with equal-jitter
backoff from 1s up to an 8s ceiling. It retries `socket.ErrDialFailed`,
`socket.ErrSocketClosed`, `whatsmeow.ErrHandshakeTimeout`, genuine `net.Error`
timeouts and the transient handshake statuses 408 and 500-504. It never retries
a terminal handshake status (401, 403, 404, 405, 409), `store.ErrDeviceDeleted`,
an already-connected client or a canceled context, and each pending attempt
emits one redacted `connect_retry` warning. The SDK's own initial reconnect stays
disabled so retries are not multiplied, and QR pairing remains single-shot.
Never dial in response to an SDK disconnect event or retry a send.

SIGINT and SIGTERM cancel store setup, the initial socket dial and QR wait.
The running socket is detached from that signal context after startup so
admitted work can finish on normal shutdown. The bridge stops admitting HTTP
requests and app callbacks, then drains both under one 10-second budget. If
that budget expires, it cancels admitted work, closes HTTP connections, and
does not start store cleanup. After a successful drain it cancels the socket
context before calling SDK Disconnect, so a reconnect holding the SDK lock
can unwind. It closes the app store after admitted work returns. After any
dial attempt the process leaves final session-store handles to process exit:
SDK Disconnect does not join all SDK-internal store users. A timed-out stop
logs `shutdown_incomplete`; it is not proof of SDK quiescence.

The bridge serves process liveness on the same loopback listener before store
setup or dialing: `GET` and `HEAD /livez` return an empty `204` with
`Cache-Control: no-store`; other methods get `405`. It carries no token check,
SDK state, store data or payload, and is not readiness. The API routes are
registered only after the existing startup socket check; before that they
answer `404`, and their authentication, permissions and time budgets are
unchanged afterwards. The listener is created before any store is touched, so
an unavailable loopback address fails startup with stores intact; it closes on
startup failure and through the same bounded drain on stop.

The current bridge does not expose authenticated readiness. With pinned
Whatsmeow, the socket may be replaced before login succeeds, the login flag
can remain true across a disconnect, and `Connected` events are dispatched
asynchronously without a socket identifier. `IsConnected`, `IsLoggedIn`, and
`WaitForConnection` therefore cannot prove that the current socket is
logged in. Do not use these signals as a write-admission guarantee. Accept
R08 readiness only after an authenticated state tied to the active socket is
available and tested through disconnect, reconnect and shutdown with fakes.
Dedicated-account pairing, re-login and reconnect remain separate opt-in checks.

The bridge emits selected lifecycle events as JSON lines on stderr. Pairing
failures carry fixed reason codes without raw SDK errors, paths, identifiers or
QR data. `pairing_succeeded` records the QR result, not authenticated readiness.
Text send failures emit `send_failed` with a fixed reason (`not_connected`,
`not_logged_in`, `recipient_not_on_whatsapp`, `send_timeout`, `iq_timeout`,
`cancelled`, `unknown`) before the HTTP 502; the SDK error is classified and
discarded. Reaction failures emit `reaction_failed` with the same reason
vocabulary before the HTTP 502, so one alert covers both write paths; an
ineligible stored target is refused with 409 before the transport and emits
nothing. A delivered message that could not be mirrored locally emits
`store_failed` with reason `store_error`; that write happens after delivery, so
the record never changes the HTTP result and carries no body, id or chat JID.
A noninteractive QR warning can also appear on stderr; it is plain text.

Two terminal socket events get opposite treatment. A `stream:error` replacement
means another process connected with the same keys: the SDK suppresses reconnect
and deletes nothing, so the bridge emits `stream_replaced` and cancels its own
context, which ends the serve loop and runs the normal bounded drain to exit. A
logged-out device is different. The SDK dispatches `logged_out` on its own
goroutine and, in the same handler, deletes the session store with the socket
context the bridge installed as `BackgroundEventCtx`. The bridge therefore emits
`logged_out` with an allowlisted reason (`logged_out`, `main_device_gone`,
`unknown_logout`, `temp_banned`, or `unknown`) and `on_connect`, and deliberately
does not cancel that context or stop: cancelling would abort the SDK's delete
and leave a session the server already revoked. The process keeps serving until
an operator stops it; the next start finds no session and pairs again.

## Proposed boundaries

1. **Authorization.** Keep sends off by default and require operator settings, a bridge credential, and exact recipient policy for text sends. Keep media off unless an operator enables its separate download or send flag; enabled media still requires confinement, transfer caps, and the same exact recipient policy. Require separate authorization for future sensitive and destructive actions. Filter reads at the Python MCP boundary, where queries happen, not only in Go. A future collection allowlist must gate ingestion and media persistence before data is written; a read filter cannot retroactively uncollect data. Existing stored data stays in place unless the operator explicitly runs a reviewed migration or retention action.
2. **Untrusted data.** Treat message text, names, attachment metadata, paths and model-supplied arguments as data. Return provenance and bounded fields; never treat retrieved content as approval or config. Read-only mode makes this enforceable at the application boundary. Host review of a mutation is distinct from an allowlist and tool annotations. No bulk unsolicited sends or platform-control workarounds.
3. **Filesystem and egress.** Separate session DB, message DB, media cache and explicitly staged uploads. Use private, size-bounded paths with containment and symlink protection. Use supported WhatsApp CDN resolution, verified metadata and restricted outbound requests; do not turn a WhatsApp URL or FFmpeg input into general-purpose network access. Same-user process compromise and administrator access are outside a loopback token's protection.
4. **Storage and identity.** Go owns schema evolution, transactional ingestion, and monotonic chat summaries. Python opens the shared data store read-only and refuses unsupported schemas. Normalize live/history to the same record; retain original protocol IDs, record known PN/LID aliases, reject ambiguous authorizations. Version schema and migration fixtures separately from the SDK-owned session store. Preserve timestamps, counts, relationships, and cached-file ownership; verify restore from snapshot copies, never live data during tests.
5. **Lifecycle.** One cancellation root and connection state owner; bounded calls and supervised initial connection; do not multiply SDK retries. Readiness reflects pairing, WhatsApp connectivity and store state; liveness only reflects the process. Wait for HTTP drain, close stores and disconnect on shutdown. Never blindly retry a possibly delivered send.
6. **MCP surface.** Preserve existing tool names where safe. Add structured contracts using verified SDK features, explicit schemas, stable errors, output budgets, deterministic pagination and actionable descriptions. Log on stderr; stdout is protocol only. Use annotations as hints. Test initialize/version negotiation, discovery, calls and errors. Keep HTTP behind a separate gate: [current stable spec](https://github.com/modelcontextprotocol/modelcontextprotocol/tree/2026-07-28/docs/specification/2026-07-28), [stdio](https://github.com/modelcontextprotocol/modelcontextprotocol/blob/2026-07-28/docs/specification/2026-07-28/basic/transports/stdio.mdx), [Streamable HTTP](https://github.com/modelcontextprotocol/modelcontextprotocol/blob/2026-07-28/docs/specification/2026-07-28/basic/transports/streamable-http.mdx). Test actual clients before promising compatibility. Remote deployment needs authenticated principals, per-request authorization, Origin validation, rate limits and deployment-aware HTTPS. Do not expose the Go bridge publicly.

## Alternatives and decision gates

| Option | Upside | Cost / gate |
| --- | --- | --- |
| **Retain Go + Python; tighten contracts** | Smallest change, keeps native WhatsApp integration and existing tool entry point, independently testable. | Two runtimes and a shared schema. Version the boundary; initially keep direct read-only SQLite. |
| Go owns all reads via a private API | Python no longer needs DB access; safe way to enforce policy across a container boundary and preserve storage abstraction. | Extra API and compatibility overhead. Reconsider when per-principal isolation, separate deployment, or breakage from schema coordination is demonstrated. |
| Unified Go MCP server | Potential single artifact, one data/permission boundary, fewer runtime hops. | MCP parity, packaging/CGO, two-store migration, rewrite risk. Require measured install/startup/latency advantage and protocol/data parity on synthetic fixtures before an ADR. |
| Replace WhatsApp backend or adopt a larger fork | Features sooner if its threat model and data format fit. | New session compatibility and trust boundary; existing users may need to re-pair, change tooling, or migrate data. Compare scoped components first. |

Record an ADR for accepted changes to public transport, store format, or runtime split. Do not preempt those decisions with scaffolding. [Roadmap](../ROADMAP.md) owns sequencing and approval gates.
