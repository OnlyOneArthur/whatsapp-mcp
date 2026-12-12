# R16 read batching

Scope: Python MCP server only. No bridge, schema, or migration changes.

## Changes

- `list_messages` prefetches sender names for a page instead of issuing one
  `chats` lookup per distinct sender identity. The batch is capped at 500 JIDs
  and builds one bound placeholder per JID; it does not require SQLite's JSON1
  extension. The exact `(sender, chat_jid, is_from_me)` identity rules and
  fallbacks are unchanged, including LID and group sender handling.
- `list_messages` accepts an optional exact `message_type` filter:
  `text`, `image`, `video`, `audio`, or `document`. `text` includes legacy rows
  whose `media_type` is `NULL` or empty. Unknown values are rejected before the
  database is opened, and the error does not echo the caller's value.
- Result ordering, pagination, date bounds, context formatting, authorization,
  legacy output formatting, UTC structured timestamps, and the combined encoded
  result budget are unchanged.
- `smoke_test.py` covers the stdio schema for `message_type`, exact type
  selection, and context exclusion; `test_r16_contract.py` adds the same
  contract at the store boundary plus deterministic query counts.
- Bounded same-chat context batching was prototyped with a window query and
  rejected: on the 20-target synthetic page it exceeded the 3-second SQLite
  progress-handler deadline (`sqlite3.OperationalError: interrupted`). The
  original per-target bounded context queries are retained.

## Regression checks

From `whatsapp-mcp-server/`:

```bash
uv run --locked --no-build python -m unittest -q test_store test_r16_contract
uv run --locked --no-build python smoke_test.py
```

`test_store.MessageTypeFilterTests` covers exact type matching, legacy text
rows, date/page composition, and validation. `NameBatchingTests` covers one
name-read per page, identity/fallback parity, a 500-JID batch split, and a
SQLite authorizer that denies JSON1 virtual-table reads. `test_r16_contract`
asserts the type filter keeps surrounding context, excludes non-matching
targets, and uses 2 SELECTs for a page and 5 for one target with one message on
each side.

## Synthetic benchmark

The harness creates a temporary SQLite database only; it never reads a live
session or writes production data.

```bash
cd whatsapp-mcp-server
uv run --locked --no-build python bench_read_paths.py
```

Optional knobs: `R16_CHATS` (default 64 groups), `R16_PER_CHAT` (default 512),
`R16_SENDERS` (default 16 contacts). The reference run used 32,768 messages,
80 chats, Python 3.11.16, and SQLite 3.53.1.

Before/after query counts for one invocation on that fixture, comparing
pre-R16 `fcd52b9` with this change and no index:

| Path | Before | After |
|---|---:|---:|
| global latest page | 41 SELECTs (40 name) | 2 (0 name) |
| chat page + context, 20 targets | 62 SELECTs (1 name) | 62 (0 name) |
| image type page | not available | 2 (0 name) |
| `list_chats` | 1 (0 name) | 1 (0 name) |
| `get_contact_chats` | 1 (0 name) | 1 (0 name) |

Counts are deterministic for the synthetic fixture; the before path had no
`message_type` argument, so the type row has no before value. The context path
keeps the same SELECT count because context batching was rejected.

After-R16 representative medians (32,768 messages, temporary fixture, no
index):

| Path | Median |
|---|---:|
| global latest, 50 | 141.7 ms |
| global date range, 50 | 216.2 ms |
| chat + date + page | 108.5 ms |
| chat + context, 20 | 222.7 ms |
| sender, 50 | 12.2 ms |
| substring, 50 | 5.2 ms |
| image type, 50 | 25.7 ms |
| `list_chats`, 20 with last message | 256.2 ms |
| `get_contact_chats`, 20 | 114.7 ms |

These are single-machine synthetic observations, not production SLOs.

## Index evidence (separate from the code change)

Indexes were created only in the temporary benchmark fixture and then dropped.
No index was added to the bridge, schema, or MCP server.

| Candidate | chat/date page | chat + context | `list_chats` | `get_contact_chats` |
|---|---:|---:|---:|---:|
| none | 108.5 ms | 222.7 ms | 256.2 ms | 114.7 ms |
| `messages(chat_jid)` | 4.0 ms | 143.8 ms | 126.7 ms | 29.2 ms |
| `messages(sender)` | 97.4 ms | 209.0 ms | 262.0 ms | 67.0 ms |
| `messages(chat_jid, sender)` | 4.3 ms | 165.5 ms | 143.7 ms | 11.7 ms |

The chat-scoped index materially helps chat/date, context, and chat-list paths;
the sender-only index does not help chat/date and adds write/storage cost. A
`media_type` index is not recommended: the column has low selectivity and the
image query is already a bounded synthetic scan. Bridge/schema owners should
decide on any real index from bridge-side write costs and migration policy.

## Limitations

- Sender-name batches use at most 500 bound placeholders, below SQLite's
traditional 999-variable limit; JSON1 is not required.
- The benchmark is synthetic and deterministic; absolute timings vary by host.
- Context remains 62 SELECTs for a 20-target page. The all-target batching
  prototype was slower and is not included.
- Type filtering is an exact media-type match, not a content classifier or a
  MIME parser.
