# Operator data operations

`whatsapp-bridge/cmd/whatsapp-ops` is an operator-only Go CLI for read-only export,
explicit media retention, and backup/restore drills. It is not exposed by the
native Rust MCP server or the bridge HTTP API. No MCP or LLM tool can run these
commands. The CLI has no automatic scheduler and no implicit retention purge.

Build it from the Go module with CGO enabled, matching the bridge:

```sh
cd whatsapp-bridge
CGO_ENABLED=1 go build -mod=readonly -o whatsapp-ops ./cmd/whatsapp-ops
```

The default native installation requires Go and Rust/Cargo with CGO and a C
compiler; no Python, `uv`, or virtual environment is needed.

Every command accepts `--data-dir` and falls back to `WHATSAPP_MCP_DATA_DIR` when
the flag is omitted. Audit output is JSON on stdout. Errors go to stderr without
message contents, JIDs, paths, or session secrets. Stop the bridge and MCP client
before media pruning or any recovery action so cached paths and writers are
quiescent. Export and backup use read-only connections and can run while stopped
or idle.

The audit summaries never contain JIDs, message bodies, filenames, paths, or
credentials. The export JSONL file and SQLite backup themselves contain message
data and must be stored with the same protection as the data directory. None of
these commands opens, copies, or exports `whatsapp.db`; linked-device credentials
need a separate private backup and are never part of an ordinary message export
or backup.

## Export messages

```sh
whatsapp-ops export --data-dir /private/whatsapp \
  --output /private/exports/messages.jsonl
whatsapp-ops export --data-dir /private/whatsapp \
  --chat-jid 12345@s.whatsapp.net \
  --after 2026-01-01T00:00:00Z --before 2026-02-01T00:00:00Z \
  --output /private/exports/january.jsonl
whatsapp-ops export --data-dir /private/whatsapp --dry-run
```

- Reads only `messages.db` in read-only mode. It never opens `whatsapp.db`.
- `--output` is required unless `--dry-run` is set. The CLI refuses to write
  inside the source data directory or overwrite an existing file. It writes a
  temporary file in the output directory and links it into place atomically with
  mode `0600`.
- `--chat-jid` filters one exact chat JID. `--after` is an inclusive RFC3339
  lower bound and `--before` is an exclusive RFC3339 upper bound; offsets are
  normalized to UTC.
- Output is one JSON object per message. Fields include `id`, `chat_jid`,
  `sender`, `content`, `timestamp`, `is_from_me`, and any stored media metadata.
- `--dry-run` prints only the redacted audit counts. Dry-run and actual export
  use the same query and filter path, so chat and message counts match exactly.
- Audit fields are `command`, `dry_run`, `chats`, `messages`, and
  `session_excluded: true`. `chats` counts distinct chats with exported messages.

## Prune the media cache

```sh
whatsapp-ops prune-media --data-dir /private/whatsapp \
  --max-age 720h --max-bytes 5368709120
# Re-run with the exact token printed by the dry run:
whatsapp-ops prune-media --data-dir /private/whatsapp \
  --max-age 720h --max-bytes 5368709120 \
  --apply --confirm <token>
```

- Operates only on `<data-dir>/media` through `os.OpenRoot`. It refuses any
  symlink or non-regular file anywhere under that root and never opens
  `messages.db` or `whatsapp.db`.
- Set at least one retention bound. `--max-age` selects files whose mtime is
  older than the duration. `--max-bytes` then removes remaining files oldest
  mtime first until the remaining bytes fit the cap. Zero means that bound is
  unset; negative values are rejected.
- Dry-run is the default. The dry-run audit includes the planned `files` and
  `bytes` plus a deterministic `confirmation_token` tied to the media scope,
  selected files, sizes, mtimes, and total bytes.
- `--apply` requires the matching `--confirm` token. Missing or wrong tokens fail
  closed before any deletion. The CLI re-checks every selected file and the plan
  token before removing it, proving exact file and byte parity with the dry run.
- After deleting files it removes empty parent directories up to, but not
  including, the media root. Audit fields include `files`, `bytes`,
  `removed_files`, `removed_bytes`, `removed_dirs`, `applied`, and
  `session_excluded`; no paths, filenames, or JIDs are emitted.
- Pruning is irreversible. Take a message backup and a filesystem snapshot or
  backup of the media directory first if you may need the deleted bytes again.
  The CLI has no undo command.

## Backup messages and run a restore drill

```sh
whatsapp-ops backup --data-dir /private/whatsapp \
  --output /private/backups/messages-2026-12-15.db
whatsapp-ops restore-verify --backup /private/backups/messages-2026-12-15.db \
  --target-dir /private/restore-drill
whatsapp-ops restore-verify --backup /private/backups/messages-2026-12-15.db \
  --target-dir /private/restore-drill-2 \
  --source-data-dir /private/whatsapp
```

- `backup` opens `messages.db` read-only and uses `VACUUM INTO` to create a
  consistent SQLite copy. It explicitly excludes `whatsapp.db`. The output must
  be outside the source data directory and must not already exist. The backup
  file is created atomically with mode `0600`.
- Backup audit fields are `command`, `user_version`, `chats`, `messages`, and
  `session_excluded: true`.
- `restore-verify` is a non-destructive drill. It copies the backup to
  `<target-dir>/messages.db` only when the target directory is fresh or empty,
  uses mode `0700` for the target directory and `0600` for the database, and
  refuses a non-empty target.
- The drill runs `PRAGMA integrity_check` and requires `ok`, then reads the
  database summary and accepts `PRAGMA user_version` 1 or 2, so operators can
  verify pre-v0.2.0 v1 backups as well as current v2 backups. Versions 0 and
  newer than 2 are rejected. The audit reports chat and message counts. With
  `--source-data-dir`, it also compares those counts with the source
  `messages.db` and fails on a mismatch. Audit fields are `command`,
  `integrity_ok`, `user_version`, `chats`, `messages`, `source_reconciled`, and
  `session_excluded: true`.
- A restore drill does not start the bridge or WhatsApp and cannot reactivate a
  session. To recover message history, stop both processes, keep the original
  directory intact, point the processes at a fresh private directory containing
  the restored `messages.db` plus the separately backed-up `whatsapp.db`, then
  start and verify. Never overwrite a live database in place.

## Rollback and scope limits

- Export and backup leave the source unchanged; deleting their output only
  removes the exported copy. Re-running either command never modifies the data
  directory.
- `restore-verify` writes only inside the supplied target directory. Keep the
  original data directory and backup untouched while inspecting a drill; discard
  the drill directory only after confirming it is not in use.
- `prune-media` has no rollback. The dry-run audit and confirmation token prove
  what was planned; recovery requires a prior backup or filesystem snapshot.
- R20 adds no schema version, no new dependency, no MCP tool, and no HTTP
  route. The bridge and native MCP behavior are unchanged.
- Offline tests use synthetic databases and media trees. They prove containment,
  redaction, parity, and restore checks without live WhatsApp data.

## Manage the derived FTS index (optional)

The native `whatsapp-fts` CLI manages only the opt-in derived FTS5 index; it is
never exposed as an MCP tool and is disabled unless
`WHATSAPP_MCP_FTS_DB_PATH` is set. The native Compose image contains
`/usr/local/bin/whatsapp-fts`; the default entrypoint remains the stdio MCP
server. Stop the MCP server for maintenance or purge. Use the same absolute
private path as the MCP server (parent mode `0700`, file mode `0600`) and an
optional `WHATSAPP_MCP_DATA_DIR` to locate the read-only source:

```sh
WHATSAPP_MCP_FTS_DB_PATH=/private/whatsapp/fts-index.db \
  WHATSAPP_MCP_DATA_DIR=/private/whatsapp whatsapp-fts sync
WHATSAPP_MCP_FTS_DB_PATH=/private/whatsapp/fts-index.db \
  WHATSAPP_MCP_DATA_DIR=/private/whatsapp whatsapp-fts --purge
whatsapp-fts --help
```

`sync` and `--sync` are equivalent and reconcile inserts, edits, revokes, and
deleted rows from the read-only source. `--purge` removes only the verified
supported FTS database and its SQLite sidecars. With no arguments the CLI
prints help; unknown or multiple arguments fail with exit status 2. Both
commands refuse paths aliasing, hardlinking, or symlinking to `messages.db`,
`whatsapp.db`, or their sidecars; they also refuse insecure parent/file
permissions, hardlinks, malformed non-FTS index files, and existing sidecars
that do not belong to a valid derived index. Purge never deletes source
databases, their sidecars, media, secrets, or unknown files in the data
directory. No source schema change is made. See [DOCKER.md](DOCKER.md) for the
optional `/fts` container mount and explicit entrypoint override commands.

## Background systemd user operation

The native Rust `whatsapp-mcp-server` reads `messages.db` on demand in read-only
mode, so read-only searches, history and contact queries work while the Go
bridge is stopped. The bridge must run for live WhatsApp sync, outbound writes,
media transfers and live lookups. Keep it running for always-on use; a linked
device can expire if it stays offline too long.

The unit template at `docs/systemd/whatsapp-bridge.service` runs the bridge
headless from `%h/.local/bin/whatsapp-bridge`, reads
`%h/.config/whatsapp-mcp/bridge.env`, and works in
`%h/.local/share/whatsapp-mcp`. It contains no credentials, JIDs or
machine-specific paths. `./install.sh --no-pair` builds and installs the native
`whatsapp-bridge`, `whatsapp-ops`, `whatsapp-mcp-server`, and `whatsapp-fts`
binaries with locked Go (`-mod=readonly`) and Cargo (`--locked`) builds into
`~/.local/bin`, creates the private data directory if absent, and needs no
Python or virtual environment. It preserves existing data and leaves any
legacy files untouched. You can also build and install the four binaries
manually and prepare the private environment file:

```sh
install -d -m 0700 \
  "$HOME/.local/bin" "$HOME/.config/whatsapp-mcp" \
  "$HOME/.config/systemd/user" "$HOME/.local/share/whatsapp-mcp"
(cd whatsapp-bridge && \
  CGO_ENABLED=1 go build -mod=readonly -o "$HOME/.local/bin/whatsapp-bridge" . && \
  CGO_ENABLED=1 go build -mod=readonly -o "$HOME/.local/bin/whatsapp-ops" ./cmd/whatsapp-ops)
(cd whatsapp-mcp-rs && \
  cargo build --locked --release --bin whatsapp-mcp-server --bin whatsapp-fts)
install -m 0700 \
  whatsapp-mcp-rs/target/release/whatsapp-mcp-server \
  whatsapp-mcp-rs/target/release/whatsapp-fts "$HOME/.local/bin/"
chmod 0700 "$HOME/.local/bin/whatsapp-bridge" "$HOME/.local/bin/whatsapp-ops"
install -m 0600 /dev/null "$HOME/.config/whatsapp-mcp/bridge.env"
# Edit bridge.env with private values, including an absolute WHATSAPP_MCP_DATA_DIR
# and WHATSAPP_MCP_BRIDGE_TOKEN (64 hex characters); see .env.example.
chmod 0600 "$HOME/.config/whatsapp-mcp/bridge.env"
install -m 0644 docs/systemd/whatsapp-bridge.service \
  "$HOME/.config/systemd/user/whatsapp-bridge.service"
```

For the native MCP client configuration, point `command` at
`$HOME/.local/bin/whatsapp-mcp-server` with no arguments and set
`WHATSAPP_MCP_DATA_DIR` and `WHATSAPP_MCP_ENV_FILE` in its server environment to
the same absolute values used by the bridge. The Go bridge is the only writer;
the Rust server opens `messages.db` read-only and never opens `whatsapp.db`.

First-time QR pairing must be done interactively in a private terminal, not by
this headless unit. Either answer `y` when prompted by `./install.sh`, or run
`whatsapp-bridge --pair-only` once in the foreground with the same environment
file, scan the QR with the dedicated account, and wait for the one-shot pairing
exit (or stop a normal foreground run with Ctrl-C) before starting the service.
Never capture or share the QR, and do not print `bridge.env`:

```sh
set -a
. "$HOME/.config/whatsapp-mcp/bridge.env"
set +a
( cd "$HOME/.local/share/whatsapp-mcp" && "$HOME/.local/bin/whatsapp-bridge" --pair-only )
```

After pairing, reload and control the user service:

```sh
systemctl --user daemon-reload
systemctl --user enable whatsapp-bridge.service
systemctl --user start whatsapp-bridge.service
systemctl --user status whatsapp-bridge.service
systemctl --user stop whatsapp-bridge.service
journalctl --user -u whatsapp-bridge.service -f
```

The unit sends `SIGTERM` and allows 35 seconds to stop, exceeding the bridge's
30-second graceful shutdown timeout. Intentional signal shutdown exits 0;
fatal startup errors such as invalid storage configuration, session-store
failures, exhausted connection retries or an unstable initial connection exit
nonzero so `Restart=on-failure` can retry. `LoggedOut` preserves the running
process and reports `/readyz` 503, while `StreamReplaced` requests shutdown.
`systemctl --user` follows the login session; on a headless host that must keep
the bridge running without an active login, review the host policy and enable
user lingering separately with `loginctl enable-linger "$USER"`. Live session
recovery and Docker Compose QR pairing remain unverified.

## History durability and read performance

- History sync writes are grouped into bounded transactions of at most 64
  messages (`historyWriteBatchSize`). Batching applies only to history
  ingestion; live writes keep the single-message path and share the insert/update
  SQL constants. A process crash can lose messages still in the unflushed
  in-memory batch (bounded to the current 64-message batch); committed batches
  remain. On each flush, `flushHistoryBatch` uses a fresh 1-second
  `historyFlushTimeout` context detached from caller cancellation
  (`context.WithoutCancel`), so an accepted batch still gets a bounded flush
  attempt during shutdown. On item errors or cancellation inside the
  transaction, `storeHistoryBatch` rolls back and replays the batch item-by-item
  through `StoreMessageWithDirectPath` within the remaining flush context;
  setup or commit failures are returned as per-item errors. Existing conflict
  handling makes replay idempotent. Failed items produce sanitized
  `Failed to store history message` warnings; `flushHistoryBatch` returns the
  stored count and an `ok` flag that is false if the caller was canceled or the
  1-second flush deadline expired, and the handler stops rather than starting an
  unbounded background write.
- The native Rust MCP server opens `messages.db` read-only and applies a
  3-second progress-handler deadline to each read (`set_query_deadline`). On a
  large history the query fails closed with `Message database read failed`
  instead of returning partial results; keep `limit`/`page` bounds small.
  `list_chats(include_last_message=true)`
  scans messages once in a CTE that aggregates only `chat_jid`, `id`, and the
  deterministic latest key, then joins payload columns by primary key; it does
  not rescan each chat or carry message payloads through the `GROUP BY`
  sorter.
- These history and latest-preview performance changes add no schema version,
  index, or PRAGMA changes and require no migration. Tests and benchmarks use
  synthetic SQLite stores, synthetic history/media fixtures, and fake
  transports only; they do not touch live WhatsApp sessions, credentials, or
  real stores, and timings are machine-local rather than production capacity
  claims.

Reproducible checks and benchmark from the repository root:

```sh
(cd whatsapp-bridge && go test -mod=readonly ./...)
(cd whatsapp-bridge && go test -mod=readonly -race ./...)
(cd whatsapp-bridge && go test -mod=readonly \
  -run '^TestHistory|^TestAuditM3History|^TestIngest|^TestMessageIngestion|^TestReadStateHistory|^TestMessageStore' \
  -count=1 .)
(cd whatsapp-bridge && go test -mod=readonly \
  -run '^$' -bench '^BenchmarkHistorySyncWrites$' -benchmem -count=3 .)
(cd whatsapp-mcp-rs && cargo test --locked --test chat_perf --test read_parity)
```

`BenchmarkHistorySyncWrites` uses a synthetic 128-message history fixture
(`solo` and `concurrent_read` cases); `chat_perf` covers synthetic 100k and
large-payload edge fixtures plus the unchanged 3-second deadline, and
`read_parity` checks synthetic reference parity. History batch and shutdown
coverage includes `TestHistoryBatchPreservesPerMessageAtomicityAndReplay`,
`TestHistoryBatchCanceledContextStoresNothing`,
`TestHistoryFlushPersistsAcceptedBatchWhenCallerCancelsDuringBeginTx`,
`TestHistoryBatchCanceledWhileBeginTxWaitsLeavesNothingDurable`,
`TestHistoryFlushLogsSanitizedRecoveryTimeout`,
`TestHistoryReplayCanceledContextStoresNothing`, and
`TestHistoryBatchCanceledContextDoesNotAcquireHeldConnection`;
`TestHistorySyncBatchesManyMessages` and
`TestHistorySyncMediaMixWithConcurrentObserver` cover end-to-end batching and
media fields.

## Native binary upgrade and rollback

Stop both the Go bridge and the MCP server before replacing binaries or
copying data. Rebuild with the locked Go/Cargo commands above or run
`./install.sh --no-pair`. Preserve the data directory, unknown files, additive
tables, media, and any legacy files; never delete or merge live stores. Older
native binaries ignore additive tables they do not know, so keep those tables
and reconcile delivery state before issuing keyed retries. To roll back,
replace only the binaries with the prior verified Go bridge and Rust MCP server
builds matching the captured contracts/Cargo.lock reference, keep the current
data copy untouched, and start both processes. No Python runtime, virtual
environment, or data migration is required. Stop both processes for a session
store rollback as described in the README, and keep pre-upgrade snapshots.

## Live policy and per-send approval queue

When `WHATSAPP_MCP_ENV_FILE` points to a private `0600` regular file owned by
the running user (such as `~/.config/whatsapp-mcp/bridge.env`), both
`whatsapp-bridge` and `whatsapp-mcp-server` reload capability flags, the bearer
token, `WHATSAPP_MCP_MEDIA_SEND_DIR`, `WHATSAPP_MCP_ALLOWED_RECIPIENTS`, and
`WHATSAPP_MCP_APPROVAL_QUEUE` on each request without restarting. Symlinks,
group/world-readable modes, oversized files (>64 KiB), or invalid syntax fail
closed without falling back to stale process environment variables.

Use `whatsapp-ops policy` to update the file atomically (0600):

```sh
whatsapp-ops policy show
whatsapp-ops policy enable full                 # all 9 capabilities + approval queue + 0700 outbox
whatsapp-ops policy enable text reactions       # or individual capabilities
whatsapp-ops policy allow +628123456789         # normalize phone or exact JID into allowlist
whatsapp-ops policy disallow +628123456789
whatsapp-ops policy disable full                # return to read-only (preserves token & allowlist)
```

When `WHATSAPP_MCP_APPROVAL_QUEUE=1`:

- Allowlisted recipients execute immediately (when the requested capability is enabled).
- Unlisted recipients for outbound actions (`/api/send`, `/api/react`, `/api/edit`,
  `/api/revoke`, `/api/mark-read`, `/api/download`) do not execute immediately;
  the bridge queues a bounded in-memory draft (max 32 pending, 10-minute TTL),
  fires a best-effort `notify-send` alert (disable with `WHATSAPP_MCP_NOTIFY=0`),
  and returns HTTP `202` with an opaque `apr_<hex>` ID. The alert shows only a
  fixed action label, the `whatsapp-ops pending` review command, and the expiry
  window derived from the approval TTL; it never includes the recipient, message
  content, preview, or approval ID, and has no desktop action buttons.
- The operator approves or denies drafts strictly over the private `0600` Unix
  socket `<WHATSAPP_MCP_DATA_DIR>/ops.sock` (protected by `SO_PEERCRED` UID
  verification on Linux; never exposed on `127.0.0.1:8080`):

```sh
whatsapp-ops pending
whatsapp-ops approve apr_<id>                   # re-checks live capability and sends once
whatsapp-ops approve apr_<id> --allow           # sends once and adds recipient to allowlist
whatsapp-ops deny apr_<id>
```

Pending approvals live in bridge memory only and are discarded on bridge restart
or expiry. `get_group_info` and `get_profile_picture` always require exact
allowlist membership and never enter the approval queue.

Text sends queued for approval preserve the optional `mention_all` flag, and
approval previews stay bounded with no additional content leakage (a preview may
append a `[mention-all]` marker). Mention-all remains group-only and is refused
before HTTP for 1:1, LID, malformed, or alias recipients, even when the approval
queue is enabled. No new policy variable is required.
