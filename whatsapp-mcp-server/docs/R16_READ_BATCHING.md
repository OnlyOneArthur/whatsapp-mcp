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
`R16_SENDERS` (default 16 contacts). The defaults produce 80 chats and 32,768
messages. The reference run used Python 3.11.16 and SQLite 3.53.1.

To reproduce the pre-R16 counts without changing the checkout, load
`fcd52b9:whatsapp-mcp-server/whatsapp.py` under the `whatsapp` module name and
drive the same fixture and trace wrapper:

```bash
cd whatsapp-mcp-server
tmp=$(mktemp -d)
git show fcd52b9:whatsapp-mcp-server/whatsapp.py > "$tmp/whatsapp.py"
uv run --locked --no-build python - "$tmp" <<'PY'
import importlib.util, os, sys
from pathlib import Path
from tempfile import TemporaryDirectory

spec = importlib.util.spec_from_file_location("whatsapp", Path(sys.argv[1]) / "whatsapp.py")
old = importlib.util.module_from_spec(spec)
sys.modules["whatsapp"] = old
spec.loader.exec_module(old)
import bench_read_paths as bench

with TemporaryDirectory() as tmp:
    meta = bench.create_fixture(Path(tmp) / "messages.db")
    os.environ["WHATSAPP_MCP_DATA_DIR"] = tmp
    cases = {
        "global latest page": lambda: old.list_messages(limit=50, include_context=False),
        "chat page + context, 20 targets": lambda: old.list_messages(
            chat_jid=meta["hot_chat"], limit=20, include_context=True
        ),
        "list_chats": lambda: old.list_chats(limit=20),
        "get_contact_chats": lambda: old.get_contact_chats(meta["sender"], limit=20),
    }
    for name, fn in cases.items():
        _, selects, names = bench.query_counts(fn)
        print(f"{name}: {len(selects)} SELECTs ({len(names)} name)")
PY
```

The final tree prints the same trace-count block (`QUERY COUNTS (single
invocation)`) from `bench_read_paths.py`.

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

Representative medians (32,768 messages, temporary fixture, no index):

| Path | Before | After |
|---|---:|---:|
| global latest, 50 | 139.1 ms | 141.7 ms |
| global date range, 50 | 215.3 ms | 216.2 ms |
| chat + date + page | 100.6 ms | 108.5 ms |
| chat + context, 20 | 213.6 ms | 222.7 ms |
| sender, 50 | 13.2 ms | 12.2 ms |
| substring, 50 | 6.1 ms | 5.2 ms |
| image type, 50 | not available | 25.7 ms |
| `list_chats`, 20 with last message | 264.8 ms | 256.2 ms |
| `get_contact_chats`, 20 | 132.1 ms | 114.7 ms |

Before and after are separate single-machine runs on the same fixture; the
small differences are within host/run noise. Query counts, not these medians,
are the deterministic R16 acceptance metric. These are synthetic observations,
not production SLOs.

### Query plans

The benchmark prints `EXPLAIN QUERY PLAN` for each case. On the reference
fixture with no index:

- `name_lookup`: `SEARCH chats USING INDEX sqlite_autoindex_chats_1 (jid=?)`.
  Batching changes how many times this runs, not the plan. No new index is
  needed for sender-name lookup.
- global latest: `SCAN messages USING INDEX sqlite_autoindex_messages_1`, then
  `SEARCH chats USING INDEX sqlite_autoindex_chats_1 (jid=?)`, then
  `USE TEMP B-TREE FOR ORDER BY`.
- chat/date page: `SEARCH chats ...`, then
  `SCAN messages USING INDEX sqlite_autoindex_messages_1`, then temp B-tree.
- context-before: same `SCAN messages` plus temp B-tree.

With the optional `messages(chat_jid)` index, the chat/date and context-before
message steps become
`SEARCH messages USING INDEX messages_chat_jid (chat_jid=?)`; the sort still
uses a temp B-tree. Global latest becomes a
`SCAN messages USING INDEX messages_chat_jid` but still sorts in a temp B-tree.
`name_lookup` is unchanged. A `messages(sender)` index changes sender queries
to `MULTI-INDEX OR` but leaves chat/date as a scan; a composite
`messages(chat_jid, sender)` index helps contact/context but does not improve
chat/date over `messages(chat_jid)` alone.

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
the sender-only index does not materially help chat/date and adds write/storage
cost. A `media_type` index is not recommended: the column has low selectivity
and the image query is already a bounded synthetic scan. Bridge/schema owners
should decide on any real index from bridge-side write costs and migration
policy.

## Rejected alternatives

- `json_each(?)`: requires the optional JSON1 extension. Replaced with a fixed
  number of bound `?` placeholders per at-most-500-JID batch.
- More than 500 bound JIDs in one statement: rejected to stay below SQLite's
  traditional variable limit; larger pages split into additional batches.
- A single window query for all context targets: interrupted after the 3-second
  SQLite progress-handler deadline on the 20-target synthetic page. The
  per-target bounded queries remain.
- A production index: not added here because bridge/schema ownership, write
  cost, and migration policy are outside this Python slice. The chat-scoped
  index is the best measured candidate if owners pursue one.
- Sender-only and composite indexes: rejected for the general read path because
  they do not improve chat/date enough to justify extra write/storage cost.

## Limitations

- Sender-name batches use at most 500 bound placeholders, below SQLite's
traditional 999-variable limit; JSON1 is not required.
- The benchmark is synthetic and deterministic; absolute timings vary by host.
  Baseline and final medians were separate runs, so small deltas are not a
  performance claim. The query-count reduction is the acceptance evidence.
- On the 80-chat reference fixture, the global-latest page drops from 41
  SELECTs to 2, but the separate timing runs show no material wall-clock
  improvement; per-JID primary-key lookups are already cheap at this scale.
- Context remains 62 SELECTs for a 20-target page. The all-target batching
  prototype was slower and is not included.
- Type filtering is an exact media-type match, not a content classifier or a
  MIME parser.
