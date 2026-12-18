# Changelog

Notable changes to this unofficial fork. Entries describe repository state, not
a release schedule or support commitment. This project is not affiliated with
WhatsApp or Meta.

## Unreleased

### Added

- Opt-in group mention-all for text sends, offline-verified with synthetic
  fixtures and a fake transport. `send_message` accepts an optional strict
  boolean `mention_all` (default `false`) only for canonical `@g.us`
  recipients; non-bool values and 1:1/LID/malformed/alias recipients are
  refused before HTTP. The Go bridge resolves the group subject from trusted
  group info, returns `409` `Group mention target is not available` when it is
  unavailable, combines mention-all with quoted replies, preserves the existing
  token/opt-in/allowlist/approval/reply safeguards, and keeps the visible
  mirrored text unchanged. Live WhatsApp mention rendering remains unverified.

### Docs

- Document the shipped v0.2.1 status and 2026-12-16 redacted live self-chat verification in `ROADMAP.md`, and add a hardened portable systemd `--user` unit template with installation, interactive pairing, and background-operation guidance in [docs/OPERATIONS.md](docs/OPERATIONS.md).

## [0.2.1] - 2026-12-16

### Added

- Opt-in R20 operator-only `whatsapp-ops` Go CLI for read-only JSONL export of
  `messages.db`, explicit `os.OpenRoot` media-cache pruning with dry-run/apply
  parity and scoped confirmation tokens, consistent `VACUUM INTO` message
  backups, and non-destructive restore drills with integrity, schema-version, and
  row-count checks. Ordinary exports and backups exclude `whatsapp.db`, audit
  output is redacted, and no destructive retention or bulk-export capability is
  exposed to MCP or Python. See [docs/OPERATIONS.md](docs/OPERATIONS.md).
- Opt-in local SQLite FTS5 search through the new `search_messages_fts` tool
  and a separate, derived `WHATSAPP_MCP_FTS_DB_PATH` database. The source
  `messages.db` stays read-only: the index reconciles inserts, edits, revokes,
  and deleted rows without changing its schema. Paths are absolute, private,
  symlink/alias checked, and use `DELETE` journal mode; a CLI `--purge` removes
  only derived files. The tool uses bounded literal terms and deterministic
  BM25/timestamp ordering.
- Read-only MCP resources `whatsapp://chats/recent` and
  `whatsapp://chat/{chat_jid}/recent`, plus safe prompts `summarize_chat` and
  `draft_safe_reply`. All frame WhatsApp content as untrusted and state that it
  cannot authorize actions. The discovery surface combined with the profile-picture tool reaches 19 tools.
- Repeatable synthetic LIKE-versus-FTS5 benchmark and measured query-plan
  results in `whatsapp-mcp-server/docs/R22_FTS5_BENCHMARK.md`; tests cover path
  safety, permissions, edit/revoke non-leakage, query injection, purge, and
  stdio resources/prompts.
- Media captions for opt-in outbound sends. `POST /api/send` and `send_file`
  accept an optional `caption` for image, video, and document media, reject
  captions for audio or caption-only sends, bound captions to 1024 runes /
  4096 UTF-8 bytes, and reject control characters except newline and tab. The
  caption is attached to the outbound protobuf and mirrored into `messages.db`
  content so sent captions remain searchable.
- Verified sticker ingestion and opt-in download. `extractMediaInfo` records
  incoming `StickerMessage` rows as `media_type='sticker'` with a `.webp`
  filename fallback; `/api/download` maps stickers to the pinned SDK
  `MediaImage` type used by `DownloadAny` under the existing 25 MiB cap,
  private `os.Root` cache, and CDN allowlist.
- Opt-in, read-only profile picture metadata. `POST /api/profile-picture` and
  MCP `get_profile_picture` are gated by
  `WHATSAPP_MCP_ENABLE_PROFILE_PICTURE=1`, exact recipient allowlist, canonical
  `.s.whatsapp.net`/`.g.us` JID validation, a 15-second timeout, a 64 KiB body
  cap, and no retries. The bridge wraps `GetProfilePictureInfo`, maps
  `not_set` and `unauthorized` to non-error metadata responses, returns bounded
  fields only, and never downloads the returned URL. Unexpected transport
  failures return a redacted `profile_picture_failed` lifecycle event.
- Go/Python unit, race, contract, and cross-language E2E coverage for
  captioned `send_file`, sticker ingestion/download, and profile picture
  metadata. Combined with the FTS search tool, discovery reaches 19 MCP tools.

### Fixed

- Wave 4 audit hardening: FTS index paths now reject source and session SQLite
  sidecars, symlinks, and stale `sync=False` searches using persisted source
  metadata; private FTS files use descriptor-based permissions. Resource and
  prompt outputs enforce the 64 KiB UTF-8 ceiling, `send_file` advertises the
  documented 1024-character caption schema, and Python message/FTS connections
  use a 5000 ms busy timeout. `whatsapp-ops` backup rejects non-regular or
  symlinked sources, fsyncs linked output directories, checks foreign keys and
  deterministic content digests during restore verification, rejects symlinked
  restore targets, and binds prune plans to file inodes. Media cache and send
  roots reject symlink directories.

Live captioned sends, live sticker downloads, and live profile-picture IQs
remain unverified until an opt-in live check with a dedicated account.

## [0.2.0] - 2026-12-15

### Fixed

- Wave 3 audit hardening: protected local env/venv/cache paths in `.gitignore`
  and build exclusions in `.dockerignore`; fixed multi-package Go CI builds and
  yamllint warnings; raised the Python bridge read timeout for send, action, and
  download requests; validated search queries in `list_messages` and
  `list_chats`; made group mark-read attempt every sender batch; guarded edit
  and revoke mirrors against stale concurrent writes; coalesced legacy NULL
  message columns in reaction, reply, and media lookups; normalized history
  chat JIDs; reported skipped group participants as truncated; bounded message
  IDs consistently in Go and Python; bounded group-name lookups; removed unused
  media errors and ignored JSON-encode errors explicitly; merged the server
  Dockerfile RUN instructions. Added regression coverage for each behavior.

### Added

- Opt-in R09 media support. The app store schema moves to version 2 with an
  authoritative `direct_path` column while preserving legacy rows. The Go
  bridge gains authenticated, loopback-only media download and staged media send
  routes with explicit enable flags, exact recipient policy, rooted filesystem
  access, 16 MiB send and 25 MiB download caps, CDN host restrictions, MIME and
  audio framing checks, and a bounded private per-message cache. The Python MCP
  server exposes `download_media`, `send_file`, and `send_audio_message` with
  matching opt-in gates, validation, status mappings, and structured results.
- Go and Python unit coverage for schema migration, direct-path persistence,
  media containment, symlinks, traversal, MIME/audio rejection, cache isolation,
  host allowlists, redirects, and HTTP status mappings, plus media round-trips in
  the real Go/Python cross-language E2E suite.

### Changed

- Media tools now advertise their real enabled/disabling behavior instead of
  permanently reporting `Media is disabled`; all media remains off by default.
- `download_media` is no longer advertised as read-only because it creates cache
  files; it remains idempotent and open-world. Media sends now reject quoted
  replies instead of ignoring them, download requests use a 25-second bridge
  deadline, and media URL validation parses the URL before matching the CDN
  allowlist so credentials, query-string tricks, and custom ports cannot bypass
  it.

- Opt-in live group metadata through authenticated loopback `POST
  /api/group-info` and the `get_group_info` stdio tool. The read is independently
  gated by `WHATSAPP_MCP_ENABLE_GROUP_INFO=1` and the shared token and exact
  canonical `@g.us` allowlist; it performs one bounded 15-second SDK lookup,
  returns bounded name/topic and sorted capped participants with truncation
  metadata, fails closed with redacted logging, and makes no SDK call when
  disabled. Offline-verified with a fake transport; live group retrieval remains
  unverified. No schema or dependency changes.

- Outbound message actions through authenticated loopback `POST /api/edit`,
  `POST /api/revoke` and `POST /api/mark-read`, each behind its own opt-in flag
  and the shared token and exact allowlist. The MCP server exposes
  `edit_message`, `revoke_message` and `mark_read`, bringing discovery to 17
  tools. Edits and revokes accept only stored outgoing text; mark-read accepts
  stored incoming messages and batches group receipts per sender. The local
  mirror changes only after confirmation, failures emit redacted lifecycle
  records, and no schema or dependency changes are required.
- Source-only Docker and Compose packaging for Linux amd64: multi-stage Go and
  Python builds, non-root UID `10001` runtimes, read-only containers, a named
  private data volume, no published bridge ports, an MCP container sharing the
  bridge's network namespace so `127.0.0.1:8080` stays loopback-only, a Go
  `/livez` healthcheck helper, and a 35-second stop grace period over the Go
  drain timeout. Local images are tagged `:local`; all Wave 3 opt-ins are
  explicit fail-closed compose variables. See [docs/DOCKER.md](docs/DOCKER.md).
  No image is published.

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
