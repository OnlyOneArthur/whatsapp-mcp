"""Repeatable synthetic benchmark for the opt-in local FTS5 index.

Run from ``whatsapp-mcp-server/``:

    uv run --locked --no-build python benchmark_r22_fts.py

The benchmark never opens the operator store.  It creates 10,000 synthetic
messages in a temporary directory, measures the existing LIKE path and the
derived FTS5 path, and prints their query plans.
"""

from __future__ import annotations

import argparse
import json
import os
import sqlite3
import statistics
import sys
import tempfile
import time
from contextlib import closing
from datetime import UTC, datetime, timedelta
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))

import fts_index
import whatsapp

SCHEMA = """
CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
CREATE TABLE messages (
    id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
    is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT, media_key BLOB,
    file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
    PRIMARY KEY (id, chat_jid), FOREIGN KEY (chat_jid) REFERENCES chats(jid)
);
"""


def build_store(root: Path, count: int) -> Path:
    data = root / "data"
    data.mkdir()
    db_path = data / "messages.db"
    base = datetime(2025, 1, 1, tzinfo=UTC)
    with closing(sqlite3.connect(db_path)) as db, db:
        db.executescript(SCHEMA)
        chats = [(f"{index}@g.us", f"Synthetic chat {index}") for index in range(50)]
        db.executemany(
            "INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
            [(jid, name, "2025-01-01T00:00:00Z") for jid, name in chats],
        )
        rows = []
        for index in range(count):
            chat_jid = chats[index % len(chats)][0]
            keyword = "needle" if index % 100 == 0 else "status"
            rows.append(
                (
                    f"m{index}",
                    chat_jid,
                    "200@s.whatsapp.net",
                    f"message {index} {keyword} synthetic payload",
                    (base + timedelta(seconds=index))
                    .isoformat()
                    .replace("+00:00", "Z"),
                    0,
                    None,
                )
            )
        # pi-lens-ignore: python-sql-injection -- synthetic fixed SQL with bound rows
        db.executemany(
            "INSERT INTO messages "
            "(id, chat_jid, sender, content, timestamp, is_from_me, media_type) "
            "VALUES (?, ?, ?, ?, ?, ?, ?)",
            rows,
        )
    return data


def timed(function, iterations: int) -> list[int]:
    for _ in range(3):
        function()
    samples = []
    for _ in range(iterations):
        started = time.perf_counter_ns()
        function()
        samples.append(time.perf_counter_ns() - started)
    return samples


def query_plans(db_path: Path, fts_path: Path) -> tuple[list[str], list[str]]:
    with closing(sqlite3.connect(db_path)) as db:
        like_plan = [
            row[3]
            for row in db.execute(
                "EXPLAIN QUERY PLAN "
                "SELECT id, content FROM messages "
                "WHERE LOWER(content) LIKE LOWER(?) "
                "ORDER BY timestamp DESC, id DESC, chat_jid DESC LIMIT 20",
                ("%needle%",),
            )
        ]
    with closing(sqlite3.connect(fts_path)) as db:
        fts_plan = [
            row[3]
            for row in db.execute(
                "EXPLAIN QUERY PLAN "
                "SELECT d.message_id, d.content FROM messages_fts "
                "JOIN fts_documents d ON d.fts_rowid = messages_fts.rowid "
                "WHERE messages_fts MATCH ? "
                "ORDER BY bm25(messages_fts), d.timestamp_key DESC, "
                "d.chat_jid ASC, d.message_id ASC LIMIT 20",
                ('"needle"',),
            )
        ]
    return like_plan, fts_plan


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--messages", type=int, default=10_000)
    parser.add_argument("--iterations", type=int, default=25)
    parser.add_argument("--query", default="needle")
    args = parser.parse_args()

    with tempfile.TemporaryDirectory(prefix="r22-fts-bench-") as temporary:
        root = Path(temporary)
        data = build_store(root, args.messages)
        fts_path = root / "fts" / "index.db"
        with _environment(data, fts_path):
            sync_started = time.perf_counter_ns()
            indexed = fts_index.sync_fts_index()
            sync_ns = time.perf_counter_ns() - sync_started
            like_samples = timed(
                lambda: whatsapp.list_messages(
                    query=args.query, include_context=False, limit=20
                ),
                args.iterations,
            )
            fts_samples = timed(
                lambda: fts_index.search_messages_fts(args.query, limit=20, sync=False),
                args.iterations,
            )

        like_plan, fts_plan = query_plans(data / "messages.db", fts_path)
        result = {
            "messages": args.messages,
            "indexed": indexed,
            "iterations": args.iterations,
            "query": args.query,
            "sync_ms": round(sync_ns / 1_000_000, 3),
            "like_ms": {
                "median": round(statistics.median(like_samples) / 1_000_000, 3),
                "mean": round(statistics.mean(like_samples) / 1_000_000, 3),
                "p95": round(
                    sorted(like_samples)[int(len(like_samples) * 0.95) - 1] / 1_000_000,
                    3,
                ),
            },
            "fts_ms": {
                "median": round(statistics.median(fts_samples) / 1_000_000, 3),
                "mean": round(statistics.mean(fts_samples) / 1_000_000, 3),
                "p95": round(
                    sorted(fts_samples)[int(len(fts_samples) * 0.95) - 1] / 1_000_000,
                    3,
                ),
            },
            "like_plan": like_plan,
            "fts_plan": fts_plan,
            "python": sys.version.split()[0],
            "sqlite": sqlite3.sqlite_version,
        }
        print(json.dumps(result, indent=2))
    return 0


class _environment:
    def __init__(self, data: Path, fts_path: Path):
        self.values = {
            "WHATSAPP_MCP_DATA_DIR": str(data),
            "WHATSAPP_MCP_FTS_DB_PATH": str(fts_path),
        }
        self.old: dict[str, str | None] = {}

    def __enter__(self):
        for key, value in self.values.items():
            self.old[key] = os.environ.get(key)
            os.environ[key] = value
        return self

    def __exit__(self, exc_type, exc_value, traceback):
        for key, value in self.old.items():
            if value is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = value


if __name__ == "__main__":
    raise SystemExit(main())
