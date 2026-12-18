# Operator data operations

`whatsapp-bridge/cmd/whatsapp-ops` is an operator-only Go CLI for read-only export,
explicit media retention, and backup/restore drills. It is not exposed by the
Python MCP server or the bridge HTTP API. No MCP or LLM tool can run these
commands. The CLI has no automatic scheduler and no implicit retention purge.

Build it from the Go module with CGO enabled, matching the bridge:

```sh
cd whatsapp-bridge
go build -mod=readonly -o whatsapp-ops ./cmd/whatsapp-ops
```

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
- R20 adds no schema version, no new Go or Python dependency, no MCP tool, and no
  HTTP route. The bridge and Python behavior are unchanged.
- Offline tests use synthetic databases and media trees. They prove containment,
  redaction, parity, and restore checks without live WhatsApp data.

## Background systemd user operation

The Python MCP server reads `messages.db` on demand, so read-only searches,
history and contact queries work while the Go bridge is stopped. The bridge
must run for live WhatsApp sync, outbound writes, media transfers and live
lookups. Keep it running for always-on use; a linked device can expire if it
stays offline too long.

The unit template at `docs/systemd/whatsapp-bridge.service` runs the bridge
headless from `%h/.local/bin/whatsapp-bridge`, reads
`%h/.config/whatsapp-mcp/bridge.env`, and works in
`%h/.local/share/whatsapp-mcp`. It contains no credentials, JIDs or
machine-specific paths. You can install the binaries and data directory with
`./install.sh` from the repository root, or install them manually and prepare
the private environment file:

```sh
install -d -m 0700 \
  "$HOME/.local/bin" "$HOME/.config/whatsapp-mcp" \
  "$HOME/.config/systemd/user" "$HOME/.local/share/whatsapp-mcp"
(cd whatsapp-bridge && CGO_ENABLED=1 go build -mod=readonly \
  -o "$HOME/.local/bin/whatsapp-bridge" .)
chmod 0700 "$HOME/.local/bin/whatsapp-bridge"
install -m 0600 /dev/null "$HOME/.config/whatsapp-mcp/bridge.env"
# Edit bridge.env with private values, including an absolute WHATSAPP_MCP_DATA_DIR
# and WHATSAPP_MCP_BRIDGE_TOKEN (64 hex characters); see .env.example.
chmod 0600 "$HOME/.config/whatsapp-mcp/bridge.env"
install -m 0644 docs/systemd/whatsapp-bridge.service \
  "$HOME/.config/systemd/user/whatsapp-bridge.service"
```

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
