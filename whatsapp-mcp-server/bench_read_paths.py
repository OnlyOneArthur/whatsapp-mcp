#!/usr/bin/env python3
"""Read-only R16 profiling harness. Synthetic temp DB only; no repo writes."""
from __future__ import annotations

import json
import os
import sqlite3
import statistics
import sys
import time
from contextlib import closing
from datetime import UTC, datetime, timedelta, timezone
from pathlib import Path
from tempfile import TemporaryDirectory

SERVER = Path(__file__).resolve().parent
sys.path.insert(0, str(SERVER))
import whatsapp  # noqa: E402

SCHEMA = """
CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
CREATE TABLE messages (
    id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
    is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT, media_key BLOB,
    file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
    PRIMARY KEY (id, chat_jid), FOREIGN KEY (chat_jid) REFERENCES chats(jid)
);
"""

def _env_int(name: str, default: int) -> int:
    raw = os.environ.get(name)
    if raw is None:
        return default
    try:
        value = int(raw)
    except ValueError as exc:
        raise SystemExit(f"{name} must be an integer") from exc
    if value < 1:
        raise SystemExit(f"{name} must be positive")
    return value


N_CHATS = _env_int("R16_CHATS", 64)
PER_CHAT = _env_int("R16_PER_CHAT", 512)
N_SENDERS = _env_int("R16_SENDERS", 16)
BASE = datetime(2024, 1, 1, tzinfo=UTC)
TZ_PLUS2 = timezone(timedelta(hours=2))


def iso_variant(dt: datetime, nanos: int, mode: int) -> str:
    if mode == 1:
        local = dt.astimezone(TZ_PLUS2)
        return f"{local:%Y-%m-%dT%H:%M:%S}.{nanos:09d}+02:00"
    if mode == 2:
        naive = dt.replace(tzinfo=None)
        return f"{naive:%Y-%m-%dT%H:%M:%S}.{nanos:09d}"
    return f"{dt:%Y-%m-%dT%H:%M:%S}.{nanos:09d}Z"


def create_fixture(path: Path) -> dict:
    started = time.perf_counter()
    chat_jids = [f"chat{c:03d}@g.us" for c in range(N_CHATS)]
    sender_jids = [f"2000{s:04d}@s.whatsapp.net" for s in range(N_SENDERS)]
    with closing(sqlite3.connect(path)) as db, db:
        db.executescript(SCHEMA)
        for c, jid in enumerate(chat_jids):
            db.execute(
                "INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
                (jid, f"Synthetic group {c:03d}", None),
            )
        for s, jid in enumerate(sender_jids):
            db.execute(
                "INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
                (jid, f"Synthetic contact {s:02d}", None),
            )

        rows = []
        last_by_chat: dict[str, datetime] = {}
        nanos = 123456789
        total = N_CHATS * PER_CHAT
        for i in range(total):
            chat = chat_jids[i % N_CHATS]
            # Blocks of four share an instant; id remains the deterministic tie-break.
            tick = i // 4
            dt = BASE + timedelta(seconds=tick)
            mode = 1 if i % 7 == 0 else (2 if i % 11 == 0 else 0)
            content = f"Synthetic message {i:05d}"
            if i % 997 == 0:
                content += " needle"
            sender = sender_jids[i % N_SENDERS]
            is_from_me = 1 if i % 5 == 0 else 0
            media_type = (None, "", "image", "video", "audio", "document")[i % 6]
            rows.append(
                (
                    f"m{i:08d}",
                    chat,
                    sender,
                    content,
                    iso_variant(dt, nanos, mode),
                    is_from_me,
                    media_type,
                )
            )
            if chat not in last_by_chat or dt > last_by_chat[chat]:
                last_by_chat[chat] = dt
        # pi-lens-ignore: python-sql-injection -- fixed synthetic fixture statements
        db.executemany(
            "INSERT INTO messages "
            "(id, chat_jid, sender, content, timestamp, is_from_me, media_type) "
            "VALUES (?, ?, ?, ?, ?, ?, ?)",
            rows,
        )
        for chat, dt in last_by_chat.items():
            db.execute(
                "UPDATE chats SET last_message_time = ? WHERE jid = ?",
                (iso_variant(dt, nanos, 0), chat),
            )
        db.commit()
    return {
        "chats": N_CHATS + N_SENDERS,
        "messages": N_CHATS * PER_CHAT,
        "build_s": round(time.perf_counter() - started, 3),
        "hot_chat": chat_jids[0],
        "sender": sender_jids[0],
        "target": f"m{PER_CHAT * (N_CHATS - 1):08d}",
    }


def connect_readonly(path: Path) -> sqlite3.Connection:
    conn = sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)
    conn.create_function("whatsapp_utc_key", 1, whatsapp._whatsapp_utc_key)
    return conn


def plan(conn: sqlite3.Connection, sql: str, params: tuple = ()) -> list[str]:
    # pi-lens-ignore: python-sql-injection -- benchmark-only fixed SQL constants
    return [row[3] for row in conn.execute("EXPLAIN QUERY PLAN " + sql, params)]


def measure(fn, repeat: int = 3) -> dict:
    try:
        fn()
    except Exception as exc:  # report app-level budgets/errors, do not hide them
        return {"error": f"{type(exc).__name__}: {exc}"}
    values = []
    result = None
    for _ in range(repeat):
        started = time.perf_counter()
        result = fn()
        values.append((time.perf_counter() - started) * 1000)
    return {
        "median_ms": round(statistics.median(values), 2),
        "min_ms": round(min(values), 2),
        "max_ms": round(max(values), 2),
        "repeat": repeat,
        "result": result,
    }


def summary(result: dict) -> str:
    if "error" in result:
        return result["error"]
    value = result.get("result")
    if isinstance(value, str):
        shape = f"{len(value)} chars"
    elif isinstance(value, list):
        shape = f"{len(value)} rows"
    else:
        shape = type(value).__name__
    return f"{result['median_ms']} ms (min {result['min_ms']}, max {result['max_ms']}), {shape}"


def query_counts(fn):
    original = whatsapp.open_message_db
    traces: list[str] = []

    def traced_open():
        conn = original()
        conn.set_trace_callback(traces.append)
        return conn

    whatsapp.open_message_db = traced_open
    try:
        result = fn()
    finally:
        whatsapp.open_message_db = original
    selects = [s for s in traces if s.lstrip().upper().startswith("SELECT")]
    name_lookups = [s for s in selects if "SELECT name FROM chats" in s]
    return result, selects, name_lookups


def main() -> None:
    with TemporaryDirectory(prefix="r16-prof-") as tmp:
        path = Path(tmp) / "messages.db"
        meta = create_fixture(path)
        os.environ["WHATSAPP_MCP_DATA_DIR"] = tmp
        hot = meta["hot_chat"]
        sender = meta["sender"]
        target = meta["target"]

        after = "2024-01-01T00:20:00Z"
        before = "2024-01-01T00:50:00Z"

        message_select = (
            "SELECT messages.timestamp, messages.sender, chats.name, messages.content, "
            "messages.is_from_me, messages.chat_jid, messages.id, messages.media_type "
            "FROM messages JOIN chats ON messages.chat_jid = chats.jid"
        )
        order = (
            " ORDER BY whatsapp_utc_key(messages.timestamp) DESC, "
            "messages.id DESC, messages.chat_jid DESC"
        )
        target_select = (
            "SELECT messages.timestamp, messages.sender, chats.name, messages.content, "
            "messages.is_from_me, messages.chat_jid, messages.id, messages.media_type, "
            "messages.chat_jid AS target_chat_jid "
            "FROM messages JOIN chats ON messages.chat_jid = chats.jid "
            "WHERE messages.id = ? AND messages.chat_jid = ? LIMIT 2"
        )
        context_select = (
            "SELECT messages.timestamp, messages.sender, chats.name, messages.content, "
            "messages.is_from_me, messages.chat_jid, messages.id, messages.media_type "
            "FROM messages JOIN chats ON messages.chat_jid = chats.jid "
            "WHERE messages.chat_jid = ? "
            "AND (whatsapp_utc_key(messages.timestamp) < ? "
            "OR (whatsapp_utc_key(messages.timestamp) = ? AND messages.id < ?)) "
            "ORDER BY whatsapp_utc_key(messages.timestamp) DESC, messages.id DESC "
            "LIMIT ?"
        )
        list_chats_sql = """
            SELECT c.jid, c.name, COALESCE(m.timestamp, c.last_message_time) AS last_message_time,
                   m.content AS last_message, m.sender AS last_sender,
                   m.is_from_me AS last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON m.chat_jid = c.jid AND m.id = (
                SELECT m2.id FROM messages m2 WHERE m2.chat_jid = c.jid
                ORDER BY whatsapp_utc_key(m2.timestamp) DESC, m2.id DESC LIMIT 1
            )
            ORDER BY whatsapp_utc_key(COALESCE(m.timestamp, c.last_message_time)) DESC,
                     c.jid ASC LIMIT ? OFFSET ?
        """
        contact_chats_sql = """
            SELECT c.jid, c.name, COALESCE(m.timestamp, c.last_message_time) AS last_message_time,
                   m.content AS last_message, m.sender AS last_sender,
                   m.is_from_me AS last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON m.chat_jid = c.jid AND m.id = (
                SELECT m2.id FROM messages m2 WHERE m2.chat_jid = c.jid
                ORDER BY whatsapp_utc_key(m2.timestamp) DESC, m2.id DESC LIMIT 1
            )
            WHERE c.jid = ? OR (c.jid LIKE '%@g.us' AND EXISTS (
                SELECT 1 FROM messages gm WHERE gm.chat_jid = c.jid
                AND (gm.sender = ? OR (gm.sender = ? AND gm.chat_jid = ? AND gm.is_from_me = 0))
            ))
            ORDER BY whatsapp_utc_key(COALESCE(m.timestamp, c.last_message_time)) DESC,
                     c.jid ASC LIMIT ? OFFSET ?
        """
        search_contacts_sql = (
            "SELECT DISTINCT jid, name FROM chats "
            "WHERE (LOWER(name) LIKE LOWER(?) OR LOWER(jid) LIKE LOWER(?)) "
            "AND jid NOT LIKE '%@g.us' ORDER BY name, jid LIMIT 50"
        )

        cases = {
            "messages_global_latest": (
                message_select + order + " LIMIT ? OFFSET ?",
                (50, 0),
            ),
            "messages_global_date": (
                message_select
                + " WHERE whatsapp_utc_key(messages.timestamp) > ? "
                + "AND whatsapp_utc_key(messages.timestamp) < ?"
                + order
                + " LIMIT ? OFFSET ?",
                (whatsapp._whatsapp_utc_key(after), whatsapp._whatsapp_utc_key(before), 50, 0),
            ),
            "messages_chat_date_page": (
                message_select
                + " WHERE messages.chat_jid = ? "
                + "AND whatsapp_utc_key(messages.timestamp) > ?"
                + order
                + " LIMIT ? OFFSET ?",
                (hot, whatsapp._whatsapp_utc_key(after), 20, 200),
            ),
            "messages_sender": (
                message_select
                + " WHERE "
                + whatsapp._qualified_sender_condition("messages", sender)[0]
                + order
                + " LIMIT ? OFFSET ?",
                (*whatsapp._qualified_sender_condition("messages", sender)[1], 50, 0),
            ),
            "messages_substring": (
                message_select
                + " WHERE LOWER(messages.content) LIKE LOWER(?)"
                + order
                + " LIMIT ? OFFSET ?",
                ("%needle%", 50, 0),
            ),
            "messages_type_image": (
                message_select
                + " WHERE messages.media_type = ?"
                + order
                + " LIMIT ? OFFSET ?",
                ("image", 50, 0),
            ),
            "context_target": (target_select, (target, hot)),
            "context_before": (context_select, (hot, "x", "x", "z", 5)),
            "list_chats": (list_chats_sql, (20, 0)),
            "contact_chats": (contact_chats_sql, (sender, sender, sender.split("@")[0], sender, 20, 0)),
            "search_contacts": (search_contacts_sql, ("%Synthetic%", "%Synthetic%")),
            "name_lookup": ("SELECT name FROM chats WHERE jid = ? LIMIT 1", (sender,)),
        }

        print("ENV", json.dumps({
            "python": sys.version.split()[0],
            "sqlite": sqlite3.sqlite_version,
            **meta,
        }, sort_keys=True))

        conn = connect_readonly(path)
        print("\nBASELINE PLANS")
        for name, (sql, params) in cases.items():
            print(f"{name}: {' | '.join(plan(conn, sql, params))}")

        funcs = {
            "list_messages_global_latest": lambda: whatsapp.list_messages(limit=50, include_context=False),
            "list_messages_global_date": lambda: whatsapp.list_messages(after=after, before=before, limit=50, include_context=False),
            "list_messages_chat_date_page": lambda: whatsapp.list_messages(chat_jid=hot, after=after, limit=20, page=10, include_context=False),
            "list_messages_chat_context_20": lambda: whatsapp.list_messages(chat_jid=hot, limit=20, include_context=True),
            "list_messages_sender": lambda: whatsapp.list_messages(sender_phone_number=sender, limit=50, include_context=False),
            "list_messages_substring": lambda: whatsapp.list_messages(query="needle", limit=50, include_context=False),
            "list_messages_type_image": lambda: whatsapp.list_messages(message_type="image", limit=50, include_context=False),
            "get_message_context_5_5": lambda: whatsapp.get_message_context(target, before=5, after=5),
            "list_chats_20": lambda: whatsapp.list_chats(limit=20),
            "list_chats_20_no_last": lambda: whatsapp.list_chats(limit=20, include_last_message=False),
            "get_contact_chats_20": lambda: whatsapp.get_contact_chats(sender, limit=20),
            "search_contacts": lambda: whatsapp.search_contacts("Synthetic"),
        }

        print("\nBASELINE TIMINGS")
        for name, fn in funcs.items():
            print(f"{name}: {summary(measure(fn))}")

        print("\nQUERY COUNTS (single invocation)")
        for name in ("list_messages_global_latest", "list_messages_chat_context_20", "list_messages_type_image", "list_chats_20", "get_contact_chats_20"):
            _, selects, names = query_counts(funcs[name])
            print(f"{name}: selects={len(selects)} name_lookup={len(names)}")

        # Candidate indexes are created only in the temp fixture, then measured.
        candidates = {
            "messages_chat_jid": "CREATE INDEX messages_chat_jid ON messages(chat_jid)",
            "messages_sender": "CREATE INDEX messages_sender ON messages(sender)",
            "messages_chat_jid_sender": "CREATE INDEX messages_chat_jid_sender ON messages(chat_jid, sender)",
        }
        for index_name, ddl in candidates.items():
            with closing(sqlite3.connect(path)) as writer, writer:
                # pi-lens-ignore: python-sql-injection -- fixed candidate index DDL
                writer.execute(ddl)
            conn.close()
            conn = connect_readonly(path)
            print(f"\nAFTER {index_name}")
            for name, (sql, params) in cases.items():
                print(f"{name}: {' | '.join(plan(conn, sql, params))}")
            for name in ("list_messages_global_latest", "list_messages_global_date", "list_messages_chat_date_page", "list_messages_chat_context_20", "list_messages_sender", "list_messages_substring", "list_messages_type_image", "get_message_context_5_5", "list_chats_20", "get_contact_chats_20", "search_contacts"):
                print(f"{name}: {summary(measure(funcs[name]))}")
            with closing(sqlite3.connect(path)) as writer, writer:
                writer.execute(f"DROP INDEX {index_name}")
        conn.close()

        print("\nDONE")


if __name__ == "__main__":
    main()
