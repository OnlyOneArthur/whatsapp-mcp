# R22 local FTS5 benchmark

Measured on Linux amd64 with Python 3.11.16 and SQLite 3.53.1. The benchmark
uses a temporary synthetic store only: 10,000 messages across 50 chats, with
100 messages containing the literal term `needle`. It does not open an operator
database or make a network request.

Run from `whatsapp-mcp-server/`:

```bash
uv run --locked --no-build python benchmark_r22_fts.py
```

The script performs three warm-up calls and then 25 measured calls per path. The
LIKE path is the existing `whatsapp.list_messages(query=..., include_context=False,
limit=20)` reader. The FTS path is `fts_index.search_messages_fts(..., limit=20,
sync=False)` after one full reconciliation. A normal MCP call currently performs
that reconciliation first, so its wall time includes the sync number below, not
just the search number.

## Results

| Path | Median | Mean | p95 |
| --- | ---: | ---: | ---: |
| LIKE (`messages.content`) | 1.766 ms | 1.772 ms | 1.803 ms |
| FTS5 MATCH (search only) | 0.566 ms | 0.573 ms | 0.610 ms |
| Full index reconciliation (10,000 rows) | 104.78 ms | not sampled | not sampled |

The FTS5 search median is 3.1x lower than LIKE in this synthetic workload. This
is a search-path measurement; it does not include the first-call or per-call
reconciliation cost. The derived index is local and uses no remote embeddings.

## Query plans

LIKE:

```text
SCAN messages
USE TEMP B-TREE FOR ORDER BY
```

FTS5:

```text
SCAN messages_fts VIRTUAL TABLE INDEX 0:M1
SEARCH d USING INDEX sqlite_autoindex_fts_documents_2 (fts_rowid=?)
USE TEMP B-TREE FOR ORDER BY
```

Both plans sort the bounded `LIMIT 20` result. The LIKE path scans the source
table; the FTS path scans the FTS5 virtual table and resolves each hit through
the derived metadata rowid.

## Limits

- The numbers are synthetic and machine-specific; rerun the script before using
  them for capacity planning.
- Reconciliation is a full source scan so edits, revokes, inserts, and deleted
  rows converge deterministically. A tool call pays that cost before searching.
- The benchmark does not measure live WhatsApp ingestion, concurrent bridge
  writes, or a cold page cache.
- No new Go or Python dependency is used; the index is SQLite FTS5 inside the
  Python runtime.
