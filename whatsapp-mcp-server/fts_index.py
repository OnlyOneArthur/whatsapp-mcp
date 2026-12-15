"""Opt-in local FTS5 search over the read-only WhatsApp message store.

The source store is never modified.  A separate SQLite database owns only the
derived full-text index, its row metadata, and a generation counter used to
reconcile edits, revokes, inserts, and deleted source rows.
"""

from __future__ import annotations

import argparse
import os
import sqlite3
import stat
import sys
import unicodedata
from pathlib import Path
from typing import Any

if __package__:
    from . import whatsapp
else:
    import whatsapp

FTS_DB_ENV = "WHATSAPP_MCP_FTS_DB_PATH"
DEFAULT_MAX_CHARS = 12_000
MAX_MAX_CHARS = 20_000
MAX_TERMS = 32
_SCHEMA_VERSION = 1


class FTSIndexError(RuntimeError):
    """A configured FTS index could not be used safely."""


def _source_paths() -> tuple[Path, Path]:
    data_dir = os.environ.get("WHATSAPP_MCP_DATA_DIR")
    if data_dir:
        root = Path(data_dir)
        if not root.is_absolute():
            raise FTSIndexError("WHATSAPP_MCP_DATA_DIR must be absolute")
        return root / "messages.db", root / "whatsapp.db"
    source = Path(whatsapp.MESSAGES_DB_PATH)
    return source, source.parent / "whatsapp.db"


def configured_path() -> Path | None:
    raw = os.environ.get(FTS_DB_ENV)
    if not raw:
        return None
    path = Path(raw)
    if not path.is_absolute():
        raise FTSIndexError(f"{FTS_DB_ENV} must be absolute")
    return path


def _has_symlink_component(path: Path) -> bool:
    current = path
    while True:
        if current.is_symlink():
            return True
        if current.parent == current:
            return False
        current = current.parent


def _same_file(first: Path, second: Path) -> bool:
    try:
        return first.samefile(second)
    except OSError:
        return False


def _protected_paths() -> tuple[Path, ...]:
    source, session = _source_paths()
    protected: list[Path] = []
    for base in (source, session):
        protected.append(base)
        protected.extend(
            Path(str(base) + suffix) for suffix in ("-wal", "-shm", "-journal")
        )
    return tuple(protected)


def _validate_derived_path(path: Path, *, create_parent: bool) -> Path:
    if not path.is_absolute():
        raise FTSIndexError(f"{FTS_DB_ENV} must be absolute")
    if _has_symlink_component(path):
        raise FTSIndexError(
            "FTS index path must not be a symlink or use a symlink path"
        )
    if path.exists() and not path.is_file():
        raise FTSIndexError("FTS index path must be a regular file")

    for protected in _protected_paths():
        if _same_file(path, protected):
            raise FTSIndexError(
                "FTS index path must not alias messages.db, whatsapp.db, or "
                "their SQLite sidecars"
            )
        if path.resolve(strict=False) == protected.resolve(strict=False):
            raise FTSIndexError(
                "FTS index path must not alias messages.db, whatsapp.db, or "
                "their SQLite sidecars"
            )

    if create_parent:
        _ensure_private_parent(path.parent)
    return path


def _ensure_private_parent(parent: Path) -> None:
    if parent.exists():
        if not parent.is_dir():
            raise FTSIndexError("FTS index parent must be a directory")
        return

    missing: list[Path] = []
    current = parent
    while not current.exists():
        if current.is_symlink():
            raise FTSIndexError("FTS index path must not use a symlink path")
        missing.append(current)
        if current.parent == current:
            raise FTSIndexError("FTS index parent cannot be created")
        current = current.parent
    if not current.is_dir():
        raise FTSIndexError("FTS index parent must be a directory")

    for directory in reversed(missing):
        directory.mkdir(mode=0o700)
        os.chmod(directory, 0o700)


def _ensure_private_file(path: Path) -> None:
    flags = os.O_NOFOLLOW | os.O_CLOEXEC | os.O_RDWR
    try:
        descriptor = os.open(path, flags | os.O_CREAT | os.O_EXCL, 0o600)
    except FileExistsError:
        try:
            descriptor = os.open(path, flags)
        except OSError:
            raise FTSIndexError(
                "FTS index path must be a regular non-symlink file"
            ) from None
    except OSError:
        raise FTSIndexError(
            "FTS index path must be a regular non-symlink file"
        ) from None
    try:
        if not stat.S_ISREG(os.fstat(descriptor).st_mode):
            raise FTSIndexError("FTS index path must be a regular file")
        os.fchmod(descriptor, 0o600)
    finally:
        os.close(descriptor)


def _connect(path: Path, *, writable: bool) -> sqlite3.Connection:
    if not writable:
        conn = sqlite3.connect(
            path.as_uri() + "?mode=ro", uri=True, timeout=1, isolation_level=None
        )
        conn.execute("PRAGMA busy_timeout=5000")
        conn.execute("PRAGMA query_only=ON")
        return conn

    _ensure_private_file(path)
    conn = sqlite3.connect(path, timeout=1, isolation_level=None)
    conn.execute("PRAGMA busy_timeout=5000")
    mode = conn.execute("PRAGMA journal_mode=DELETE").fetchone()
    if mode is None or str(mode[0]).lower() != "delete":
        conn.close()
        raise FTSIndexError("FTS index could not use DELETE journal mode")
    conn.execute("PRAGMA synchronous=FULL")
    return conn


_SCHEMA = """
CREATE TABLE IF NOT EXISTS fts_documents (
    doc_key TEXT PRIMARY KEY,
    message_id TEXT NOT NULL,
    chat_jid TEXT NOT NULL,
    sender_name TEXT NOT NULL,
    timestamp_key TEXT NOT NULL,
    is_from_me INTEGER NOT NULL,
    media_type TEXT NOT NULL,
    chat_name TEXT NOT NULL,
    content TEXT NOT NULL,
    fts_rowid INTEGER NOT NULL UNIQUE,
    seen INTEGER NOT NULL
);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
    content,
    tokenize='unicode61'
);
CREATE TABLE IF NOT EXISTS fts_meta (
    key TEXT PRIMARY KEY,
    value INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS fts_documents_chat_time
    ON fts_documents(chat_jid, timestamp_key DESC, message_id);
"""


def _ensure_schema(conn: sqlite3.Connection) -> None:
    conn.executescript(_SCHEMA)
    version = conn.execute(
        "SELECT value FROM fts_meta WHERE key = 'schema_version'"
    ).fetchone()
    if version is None:
        conn.execute(
            "INSERT INTO fts_meta (key, value) VALUES ('schema_version', ?)",
            (_SCHEMA_VERSION,),
        )
    elif int(version[0]) != _SCHEMA_VERSION:
        raise FTSIndexError("Unsupported FTS index schema version")


def _next_generation(conn: sqlite3.Connection) -> int:
    row = conn.execute("SELECT value FROM fts_meta WHERE key = 'generation'").fetchone()
    generation = int(row[0]) + 1 if row else 1
    conn.execute(
        "INSERT INTO fts_meta (key, value) VALUES ('generation', ?) "
        "ON CONFLICT(key) DO UPDATE SET value = excluded.value",
        (generation,),
    )
    return generation


def _row_key(chat_jid: str, message_id: str) -> str:
    return f"{chat_jid}\x1f{message_id}"


def _source_change_counter(source_path: Path) -> int:
    with source_path.open("rb") as source_file:
        header = source_file.read(28)
    if len(header) < 28:
        raise FTSIndexError("Message database header is unavailable")
    return int.from_bytes(header[24:28], "big")


def _source_state(
    source_path: Path, conn: sqlite3.Connection | None = None
) -> dict[str, int]:
    info = source_path.stat()
    owns_connection = conn is None
    if conn is None:
        conn = sqlite3.connect(
            source_path.as_uri() + "?mode=ro", uri=True, timeout=1,
            isolation_level=None,
        )
        conn.execute("PRAGMA busy_timeout=5000")
    try:
        row = conn.execute(
            "SELECT COUNT(*), COALESCE(MAX(rowid), 0) FROM messages"
        ).fetchone()
    finally:
        if owns_connection:
            conn.close()
    return {
        "source_mtime_ns": info.st_mtime_ns,
        "source_size": info.st_size,
        "source_rows": int(row[0]),
        "source_max_rowid": int(row[1]),
        "source_change_counter": _source_change_counter(source_path),
    }


def _store_source_state(
    conn: sqlite3.Connection, source_state: dict[str, int]
) -> None:
    for key, value in source_state.items():
        conn.execute(
            "INSERT INTO fts_meta (key, value) VALUES (?, ?) "
            "ON CONFLICT(key) DO UPDATE SET value = excluded.value",
            (key, value),
        )


def _assert_source_fresh(path: Path, source_path: Path) -> None:
    conn = None
    try:
        conn = _connect(path, writable=False)
        stored = {
            str(key): int(value)
            for key, value in conn.execute(
                "SELECT key, value FROM fts_meta WHERE key LIKE 'source_%'"
            )
        }
        current = _source_state(source_path)
    except FTSIndexError:
        raise
    except (OSError, sqlite3.Error):
        raise FTSIndexError(
            "FTS index is stale; run sync before searching"
        ) from None
    finally:
        if conn is not None:
            conn.close()
    if stored != current:
        raise FTSIndexError("FTS index is stale; run sync before searching")


def _sender_name(
    sender: str, chat_jid: str, is_from_me: int, chat_names: dict[str, str]
) -> str:
    if is_from_me:
        return "Me"
    lookup = whatsapp._sender_lookup_jid(sender, chat_jid, False)
    return (chat_names.get(lookup) if lookup else None) or sender


def sync_fts_index() -> int:
    """Reconcile the derived index with the read-only source store.

    Returns the number of source messages represented after reconciliation.
    """
    path = configured_path()
    if path is None:
        raise FTSIndexError("FTS search is disabled")
    source_path, _ = _source_paths()
    if not source_path.is_file():
        raise FTSIndexError("Message database is unavailable")
    _validate_derived_path(path, create_parent=True)

    source: sqlite3.Connection | None = None
    derived: sqlite3.Connection | None = None
    try:
        source = sqlite3.connect(
            source_path.as_uri() + "?mode=ro", uri=True, timeout=1, isolation_level=None
        )
        source.execute("PRAGMA query_only=ON")
        source.execute("PRAGMA busy_timeout=5000")
        source.execute("BEGIN")
        source_state = _source_state(source_path, source)
        derived = _connect(path, writable=True)
        _ensure_schema(derived)
        derived.execute("BEGIN IMMEDIATE")
        generation = _next_generation(derived)
        chat_names = {
            str(jid): str(name)
            for jid, name in source.execute("SELECT jid, name FROM chats")
            if name
        }
        indexed = 0
        rows = source.execute(
            """
            SELECT m.id, m.chat_jid, m.sender, m.content, m.timestamp,
                   m.is_from_me, m.media_type, c.name
            FROM messages m
            LEFT JOIN chats c ON c.jid = m.chat_jid
            """
        )
        for row in rows:
            message_id = row[0]
            chat_jid = row[1]
            if not isinstance(message_id, str) or not message_id:
                continue
            if not isinstance(chat_jid, str) or not chat_jid:
                continue
            timestamp_key = whatsapp._whatsapp_utc_key(row[4])
            if timestamp_key is None:
                # Match the reader's fail-closed treatment of unusable timestamps
                # without making one bad legacy row break every search.
                continue
            content = row[3] if isinstance(row[3], str) else ""
            sender = row[2] if isinstance(row[2], str) else ""
            is_from_me = 1 if row[5] else 0
            media_type = row[6] if isinstance(row[6], str) else ""
            chat_name = row[7] if isinstance(row[7], str) else ""
            sender_name = _sender_name(sender, chat_jid, is_from_me, chat_names)
            key = _row_key(chat_jid, message_id)
            existing = derived.execute(
                "SELECT fts_rowid, content FROM fts_documents WHERE doc_key = ?",
                (key,),
            ).fetchone()
            if existing is None:
                inserted = derived.execute(
                    "INSERT INTO messages_fts(content) VALUES (?)", (content,)
                )
                fts_rowid = inserted.lastrowid
                if fts_rowid is None:
                    raise sqlite3.OperationalError("FTS insert returned no rowid")
                derived.execute(
                    """
                    INSERT INTO fts_documents
                        (doc_key, message_id, chat_jid, sender_name, timestamp_key,
                         is_from_me, media_type, chat_name, content, fts_rowid, seen)
                    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                    """,
                    (
                        key,
                        message_id,
                        chat_jid,
                        sender_name,
                        timestamp_key,
                        is_from_me,
                        media_type,
                        chat_name,
                        content,
                        fts_rowid,
                        generation,
                    ),
                )
            else:
                fts_rowid = int(existing[0])
                if existing[1] != content:
                    derived.execute(
                        "DELETE FROM messages_fts WHERE rowid = ?", (fts_rowid,)
                    )
                    inserted = derived.execute(
                        "INSERT INTO messages_fts(content) VALUES (?)", (content,)
                    )
                    replacement = inserted.lastrowid
                    if replacement is None:
                        raise sqlite3.OperationalError("FTS insert returned no rowid")
                    fts_rowid = int(replacement)
                derived.execute(
                    """
                    UPDATE fts_documents
                    SET sender_name = ?, timestamp_key = ?, is_from_me = ?,
                        media_type = ?, chat_name = ?, content = ?, fts_rowid = ?,
                        seen = ?
                    WHERE doc_key = ?
                    """,
                    (
                        sender_name,
                        timestamp_key,
                        is_from_me,
                        media_type,
                        chat_name,
                        content,
                        fts_rowid,
                        generation,
                        key,
                    ),
                )
            indexed += 1

        stale = derived.execute(
            "SELECT doc_key, fts_rowid FROM fts_documents WHERE seen != ?",
            (generation,),
        ).fetchall()
        for key, fts_rowid in stale:
            derived.execute("DELETE FROM messages_fts WHERE rowid = ?", (fts_rowid,))
            derived.execute("DELETE FROM fts_documents WHERE doc_key = ?", (key,))
        _store_source_state(derived, source_state)
        derived.execute("COMMIT")
        return indexed
    except FTSIndexError:
        if derived is not None and derived.in_transaction:
            derived.execute("ROLLBACK")
        raise
    except sqlite3.Error:
        if derived is not None and derived.in_transaction:
            derived.execute("ROLLBACK")
        raise FTSIndexError("FTS index sync failed") from None
    finally:
        if derived is not None:
            derived.close()
        if source is not None:
            source.close()


def _validate_query(query: object) -> list[str]:
    if not isinstance(query, str) or len(query) > whatsapp._MAX_SEARCH_QUERY:
        raise ValueError(
            f"query must be a string of at most {whatsapp._MAX_SEARCH_QUERY} characters"
        )
    if any(unicodedata.category(character) == "Cc" for character in query):
        raise ValueError("query must not contain control characters")
    terms = query.split()
    if not terms:
        raise ValueError("query must contain at least one search term")
    if len(terms) > MAX_TERMS:
        raise ValueError(f"query must contain at most {MAX_TERMS} terms")
    if not any(any(character.isalnum() for character in term) for term in terms):
        raise ValueError("query must contain a searchable term")
    return terms


def _match_expression(terms: list[str]) -> str:
    # Quoting each term makes FTS5 operators, column filters, prefixes, and
    # punctuation literal.  Doubling embedded quotes is FTS5's escape.
    return " AND ".join('"' + term.replace('"', '""') + '"' for term in terms)


def _validate_int(name: str, value: object, minimum: int, maximum: int) -> None:
    if (
        isinstance(value, bool)
        or not isinstance(value, int)
        or value < minimum
        or value > maximum
    ):
        raise ValueError(f"{name} must be an integer between {minimum} and {maximum}")


def _validate_identifier(name: str, value: object) -> None:
    if (
        not isinstance(value, str)
        or not 1 <= len(value) <= 128
        or any(
            unicode_category == "Cc"
            for unicode_category in map(unicodedata.category, value)
        )
    ):
        raise ValueError(f"{name} must be 1-128 characters without control characters")


def _display_timestamp(timestamp_key: str) -> str:
    if len(timestamp_key) >= 19:
        return f"{timestamp_key[:10]} {timestamp_key[11:19]}Z"
    return timestamp_key


def _format_search_row(row: tuple[Any, ...]) -> str:
    (
        message_id,
        chat_jid,
        sender_name,
        timestamp_key,
        is_from_me,
        media_type,
        chat_name,
        content,
    ) = row
    id_tag = f"[id: {message_id}] " if message_id else ""
    timestamp = _display_timestamp(str(timestamp_key))
    prefix = f"[{timestamp}] {id_tag}"
    if chat_name:
        prefix += f"Chat: {chat_name} "
    sender = "Me" if is_from_me else sender_name
    media = (
        f"[{media_type} - Message ID: {message_id} - Chat JID: {chat_jid}] "
        if media_type
        else ""
    )
    return f"{prefix}From: {sender}: {media}{content}\n"


def search_messages_fts(
    query: str,
    chat_jid: str | None = None,
    after: str | None = None,
    before: str | None = None,
    limit: int = 20,
    page: int = 0,
    max_chars: int = DEFAULT_MAX_CHARS,
    *,
    sync: bool = True,
) -> str:
    """Search the configured local FTS5 index with bounded, literal terms."""
    terms = _validate_query(query)
    _validate_int("max_chars", max_chars, 1, MAX_MAX_CHARS)
    whatsapp._validate_limit(limit)
    whatsapp._validate_page(page)
    if chat_jid is not None:
        _validate_identifier("chat_jid", chat_jid)
    after_key = whatsapp._parse_date_bound(after, "after") if after else None
    before_key = whatsapp._parse_date_bound(before, "before") if before else None

    path = configured_path()
    if path is None:
        raise FTSIndexError("FTS search is disabled")
    source_path, _ = _source_paths()
    if not source_path.is_file():
        raise FTSIndexError("Message database is unavailable")
    if sync:
        sync_fts_index()
    elif not path.exists():
        return "No messages to display."
    else:
        _validate_derived_path(path, create_parent=False)
        _assert_source_fresh(path, source_path)
    _validate_derived_path(path, create_parent=False)

    conn = None
    try:
        conn = _connect(path, writable=False)
        match_expression = _match_expression(terms)
        rows = conn.execute(
            """
            SELECT d.message_id, d.chat_jid, d.sender_name, d.timestamp_key,
                   d.is_from_me, d.media_type, d.chat_name, d.content
            FROM messages_fts
            JOIN fts_documents d ON d.fts_rowid = messages_fts.rowid
            WHERE messages_fts MATCH ?
              AND (? IS NULL OR d.chat_jid = ?)
              AND (? IS NULL OR d.timestamp_key > ?)
              AND (? IS NULL OR d.timestamp_key < ?)
            ORDER BY bm25(messages_fts), d.timestamp_key DESC,
                     d.chat_jid ASC, d.message_id ASC
            LIMIT ? OFFSET ?
            """,
            (
                match_expression,
                chat_jid,
                chat_jid,
                after_key,
                after_key,
                before_key,
                before_key,
                limit,
                page * limit,
            ),
        ).fetchall()
    except sqlite3.Error:
        raise FTSIndexError("FTS search failed") from None
    finally:
        if conn is not None:
            conn.close()

    output = ""
    for row in rows:
        line = _format_search_row(tuple(row))
        if len(output) + len(line) > max_chars:
            if not output:
                output = line[:max_chars]
            break
        output += line
    return output or "No messages to display."


def purge_fts_index(path: str | Path) -> None:
    """Remove only the derived FTS database and SQLite sidecars."""
    derived_path = Path(path)
    _validate_derived_path(derived_path, create_parent=False)
    for candidate in (
        derived_path,
        Path(str(derived_path) + "-wal"),
        Path(str(derived_path) + "-shm"),
        Path(str(derived_path) + "-journal"),
    ):
        if candidate.exists() or candidate.is_symlink():
            if candidate.is_dir():
                raise FTSIndexError("FTS purge path must not be a directory")
            candidate.unlink()


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Manage the opt-in local FTS5 index")
    parser.add_argument(
        "--purge",
        action="store_true",
        help="remove only WHATSAPP_MCP_FTS_DB_PATH and its SQLite sidecars",
    )
    args = parser.parse_args(argv)
    if not args.purge:
        parser.print_help()
        return 0
    path = configured_path()
    if path is None:
        print(f"{FTS_DB_ENV} is not set", file=sys.stderr)
        return 2
    try:
        purge_fts_index(path)
    except (FTSIndexError, OSError) as exc:
        print(f"fts_index: {exc}", file=sys.stderr)
        return 1
    print("FTS index purged")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
