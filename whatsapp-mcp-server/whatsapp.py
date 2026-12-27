import json
import logging
import os
import os.path
import re
import sqlite3
import stat
import unicodedata
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path
from time import monotonic
from typing import Annotated, Any, Literal, NotRequired

import requests
from pydantic import PlainSerializer
from typing_extensions import TypedDict

MESSAGES_DB_PATH = os.path.join(
    os.path.dirname(os.path.abspath(__file__)),
    "..",
    "whatsapp-bridge",
    "store",
    "messages.db",
)
WHATSAPP_API_BASE_URL = "http://127.0.0.1:8080/api"
logger = logging.getLogger(__name__)


class MessageStoreError(RuntimeError):
    pass


def open_message_db() -> sqlite3.Connection:
    data_dir = os.environ.get("WHATSAPP_MCP_DATA_DIR")
    path = Path(data_dir) / "messages.db" if data_dir else Path(MESSAGES_DB_PATH)
    if (__package__ and not data_dir) or not path.is_absolute():
        raise sqlite3.OperationalError("WHATSAPP_MCP_DATA_DIR must be absolute")
    deadline = monotonic() + 3
    conn = sqlite3.connect(
        path.as_uri() + "?mode=ro", uri=True, timeout=1, isolation_level=None
    )
    conn.execute("PRAGMA busy_timeout=5000")
    conn.set_progress_handler(lambda: 1 if monotonic() >= deadline else 0, 1000)
    conn.create_function("whatsapp_utc_key", 1, _whatsapp_utc_key)
    return conn


_PN_SERVERS = frozenset({"s.whatsapp.net", "c.us"})
_MAX_PAGE_SIZE = 50
_MAX_PAGE = 1000
_MAX_CONTEXT = 5
_MAX_SEARCH_QUERY = 512


def _validate_int_range(name: str, value: object, minimum: int, maximum: int) -> None:
    if (
        isinstance(value, bool)
        or not isinstance(value, int)
        or value < minimum
        or value > maximum
    ):
        raise ValueError(f"{name} must be an integer between {minimum} and {maximum}")


def _validate_limit(limit: object) -> None:
    _validate_int_range("limit", limit, 1, _MAX_PAGE_SIZE)


def _validate_page(page: object) -> None:
    _validate_int_range("page", page, 0, _MAX_PAGE)


def _validate_context(name: str, value: object) -> None:
    _validate_int_range(name, value, 0, _MAX_CONTEXT)


def _validate_search_query(query: object) -> None:
    if not isinstance(query, str) or len(query) > _MAX_SEARCH_QUERY:
        raise ValueError(
            f"query must be a string of at most {_MAX_SEARCH_QUERY} characters"
        )


_LID_SERVER = "lid"
_NUMERIC_JID = re.compile(r"([0-9]+)(?:@([A-Za-z0-9.-]+))?\Z")
_ISO_DATE_TIME = re.compile(
    r"[0-9]{4}(?:-[0-9]{2}-[0-9]{2}|[0-9]{4}|-W[0-9]{2}(?:-[0-9])?|W[0-9]{2}[0-9]?)"
    r"(?:[^0-9][0-9]{2}(?::?[0-9]{2}(?::?[0-9]{2}(?:[.,]([0-9]+))?)?)?"
    r"(?:Z|[+-](?:[01][0-9]|2[0-3]):?[0-5][0-9])?)?"
)


def _normalize_utc(value: datetime) -> datetime:
    if value.tzinfo is None:
        return value.replace(tzinfo=UTC)
    return value.astimezone(UTC)


def _format_utc_key(utc: datetime, nanos: int) -> str:
    """Return a fixed-width UTC key that sorts chronologically as text."""
    return f"{utc.isoformat(timespec='seconds')[:19]}.{nanos:09d}Z"


def _whatsapp_utc_key(value: object) -> str | None:
    """Parse SQLite/bridge ISO text into an exact, sortable UTC text key.

    A text key avoids SQLite's signed 64-bit integer limit while preserving
    nanosecond ordering across the ISO year range 0001-9999.  The Go bridge can
    store nanosecond timestamps; Python's datetime parser truncates text after
    microseconds, so the original fractional digits are read separately.
    """
    if value is None:
        return None
    if isinstance(value, datetime):
        try:
            utc = _normalize_utc(value)
        except (OverflowError, ValueError):
            return None
        return _format_utc_key(utc, utc.microsecond * 1_000)
    if not isinstance(value, str):
        return None
    match = _ISO_DATE_TIME.fullmatch(value)
    if match is None:
        return None
    digits = match[1] or ""
    if digits[9:].rstrip("0"):
        return None
    try:
        parsed = datetime.fromisoformat(value)
        utc = _normalize_utc(parsed)
    except (ValueError, OverflowError):
        return None
    nanos = digits[:9].ljust(9, "0")
    if (
        not parsed.utcoffset()
        and len(value) >= 19
        and value[4] == "-"
        and value[7] == "-"
        and value[10] == "T"
        and value[13] == ":"
        and value[16] == ":"
    ):
        prefix = value[:19]
    else:
        prefix = utc.isoformat(timespec="seconds")[:19]
    return prefix + "." + nanos + "Z"


def _parse_date_bound(value: str, field: str) -> str:
    sort_key = _whatsapp_utc_key(value)
    if sort_key is None:
        raise ValueError(f"Invalid ISO-8601 date for '{field}'")
    return sort_key


def _like_pattern(value: str) -> str:
    """Return a LIKE pattern that matches ``value`` as a literal substring.

    LIKE treats ``%`` and ``_`` as wildcards, and the ``ESCAPE '\\'`` clause
    used by the search queries makes ``\\`` an escape character, so all three
    characters are escaped before the value is wrapped.
    """
    escaped = value.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_")
    return f"%{escaped}%"


_MESSAGE_TYPES = frozenset({"text", "image", "video", "audio", "document", "sticker"})


def _message_type_condition(value: str) -> tuple[str, list[object]]:
    normalized = value.lower()
    if normalized not in _MESSAGE_TYPES:
        raise ValueError(
            "message_type must be text, image, video, audio, document, or sticker"
        )
    if normalized == "text":
        return "(messages.media_type IS NULL OR messages.media_type = '')", []
    return "messages.media_type = ?", [normalized]


def _parse_contact_identifier(value: str) -> tuple[str, str | None] | None:
    match = _NUMERIC_JID.fullmatch(value.strip())
    if not match:
        return None
    server = match.group(2)
    return match.group(1), server.lower() if server else None


def _contact_identity(value: str) -> tuple[str, str, str] | None:
    """Return (kind, user, qualified_jid) for a supported contact identifier."""
    parsed = _parse_contact_identifier(value)
    if not parsed:
        return None
    user, server = parsed
    if server is None:
        return "pn", user, f"{user}@s.whatsapp.net"
    if server in _PN_SERVERS:
        return "pn", user, f"{user}@{server}"
    if server == _LID_SERVER:
        return "lid", user, f"{user}@{server}"
    return None


def _direct_jid(value: str) -> str | None:
    identity = _contact_identity(value)
    return identity[2] if identity else None


def _qualified_sender_condition(alias: str, value: str) -> tuple[str, list[str]]:
    """Build the exact sender predicate for one contact identifier.

    A bare numeric sender was written by the bridge for both PNs and LIDs.  It
    is only evidence of a PN for an incoming direct message whose chat JID is
    the same, non-LID PN.  A bare sender in a group, or in a direct LID chat,
    stays ambiguous and never matches a numeric PN query.
    """
    identity = _contact_identity(value)
    if identity is None:
        return "0", []
    kind, user, qualified = identity
    clauses = [f"{alias}.sender = ?"]
    params = [qualified]
    if kind == "pn":
        clauses.append(
            f"({alias}.sender = ? AND {alias}.chat_jid = ? AND {alias}.is_from_me = 0)"
        )
        params.extend([user, qualified])
    return "(" + " OR ".join(clauses) + ")", params


def _phone_from_jid(jid: str) -> str:
    identity = _contact_identity(jid)
    if identity and identity[0] == "pn":
        return identity[1]
    return ""


StoreTimestamp = Annotated[
    datetime, PlainSerializer(_normalize_utc, return_type=datetime, when_used="json")
]


@dataclass
class Message:
    timestamp: StoreTimestamp
    sender: str
    content: str
    is_from_me: (
        bool | int | None
    )
    chat_jid: str
    id: str
    chat_name: str | None = None
    media_type: str | None = None


@dataclass
class Chat:
    jid: str
    name: str | None
    last_message_time: StoreTimestamp | None
    last_message: str | None = None
    last_sender: str | None = None
    last_is_from_me: bool | int | None = None

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")


@dataclass
class Contact:
    phone_number: str
    name: str | None
    jid: str


@dataclass
class MessageContext:
    message: Message
    before: list[Message]
    after: list[Message]


_NAME_LOOKUP_BATCH_SIZE = 500
_CONTEXT_CHAT_BATCH_SIZE = 50
_CONTEXT_MAX_RANKED_ROWS = 100_000


def _sender_lookup_jid(
    sender_jid: str,
    chat_jid: str | None = None,
    is_from_me: bool = False,
) -> str | None:
    """Return the exact chats.jid to consult, or None when identity is unresolved.

    Qualified JIDs are exact.  A bare sender is unresolved in groups and LID
    chats; it can only name an incoming direct PN when the chat JID is that
    exact non-LID PN.  No substring matching is allowed.
    """
    parsed = _parse_contact_identifier(sender_jid)
    if not parsed:
        return None
    user, server = parsed

    if server is not None:
        return sender_jid
    if is_from_me or not chat_jid:
        return None
    chat_identity = _contact_identity(chat_jid)
    if chat_identity is None or chat_identity[0] != "pn" or chat_identity[1] != user:
        return None
    return chat_jid


def _get_sender_name(
    cursor: sqlite3.Cursor,
    sender_jid: str,
    chat_jid: str | None = None,
    is_from_me: bool = False,
) -> str:
    """Resolve a sender only when its identity is corroborated.

    Qualified JIDs are exact.  A bare sender is unresolved in groups and LID
    chats; it can only name an incoming direct PN when the chat JID is that
    exact non-LID PN.  No substring matching is allowed.
    """
    lookup_jid = _sender_lookup_jid(sender_jid, chat_jid, is_from_me)
    if lookup_jid is None:
        return sender_jid

    cursor.execute("SELECT name FROM chats WHERE jid = ? LIMIT 1", (lookup_jid,))
    result = cursor.fetchone()
    if result and result[0]:
        return result[0]
    return sender_jid


def get_sender_name(
    sender_jid: str, chat_jid: str | None = None, is_from_me: bool = False
) -> str:
    conn = None
    try:
        conn = open_message_db()
        return _get_sender_name(conn.cursor(), sender_jid, chat_jid, is_from_me)
    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def _prefetch_sender_names(
    messages: list[Message], cursor: sqlite3.Cursor
) -> dict[tuple[str, str | None, bool], str]:
    """Resolve all list senders with bounded, exact ``IN`` lookups.

    The per-message resolver remains the source of truth for identity rules;
    this only batches the exact JIDs that would otherwise be queried one by
    one.  Unresolved or absent names fall back to the original sender string.
    """
    name_cache: dict[tuple[str, str | None, bool], str] = {}
    pending: dict[str, list[tuple[tuple[str, str | None, bool], str]]] = {}

    for message in messages:
        if message.is_from_me:
            continue
        key = (message.sender, message.chat_jid, False)
        if key in name_cache:
            continue
        lookup_jid = _sender_lookup_jid(message.sender, message.chat_jid, False)
        if lookup_jid is None:
            name_cache[key] = message.sender
            continue
        pending.setdefault(lookup_jid, []).append((key, message.sender))

    lookup_jids = list(pending)
    for start in range(0, len(lookup_jids), _NAME_LOOKUP_BATCH_SIZE):
        batch = lookup_jids[start : start + _NAME_LOOKUP_BATCH_SIZE]
        placeholders = ", ".join("?" for _ in batch)
        query_parts = [
            "SELECT jid, name FROM chats WHERE jid IN (",
            placeholders,
            ")",
        ]
        cursor.execute(" ".join(query_parts), batch)
        names = {jid: name for jid, name in cursor.fetchall() if name}
        for jid in batch:
            fallback = names.get(jid)
            for key, sender in pending[jid]:
                name_cache[key] = fallback or sender

    return name_cache


def _format_message(
    message: Message,
    show_chat_info: bool,
    cursor: sqlite3.Cursor,
    name_cache: dict[tuple[str, str | None, bool], str],
) -> str:
    utc_ts = _normalize_utc(message.timestamp)
    id_tag = f"[id: {message.id}] " if message.id else ""
    output = ""
    if show_chat_info and message.chat_name:
        output += f"[{utc_ts:%Y-%m-%d %H:%M:%SZ}] {id_tag}Chat: {message.chat_name} "
    else:
        output += f"[{utc_ts:%Y-%m-%d %H:%M:%SZ}] {id_tag}"

    content_prefix = ""
    if message.media_type:
        content_prefix = (
            f"[{message.media_type} - Message ID: {message.id} "
            f"- Chat JID: {message.chat_jid}] "
        )

    if message.is_from_me:
        sender_name = "Me"
    else:
        key = (message.sender, message.chat_jid, False)
        sender_name = name_cache.get(key)
        if sender_name is None:
            sender_name = _get_sender_name(cursor, message.sender, message.chat_jid)
            name_cache[key] = sender_name
    return output + f"From: {sender_name}: {content_prefix}{message.content}\n"


def format_message(
    message: Message, show_chat_info: bool = True, cursor: sqlite3.Cursor | None = None
) -> str:
    """Print a single message with consistent formatting."""
    if cursor is not None:
        return _format_message(message, show_chat_info, cursor, {})

    conn = None
    try:
        conn = open_message_db()
        return _format_message(message, show_chat_info, conn.cursor(), {})
    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def format_messages_list(
    messages: list[Message],
    show_chat_info: bool = True,
    cursor: sqlite3.Cursor | None = None,
) -> str:
    if not messages:
        return "No messages to display."

    conn = None
    try:
        if cursor is None:
            conn = open_message_db()
            cursor = conn.cursor()
        name_cache = _prefetch_sender_names(messages, cursor)
        return "".join(
            _format_message(message, show_chat_info, cursor, name_cache)
            for message in messages
        )
    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def _parse_stored_timestamp(value: object) -> datetime:
    """Parse a stored timestamp or fail closed without echoing the value.

    The bridge writes RFC 3339 text, but the column has no NOT NULL constraint
    and legacy stores can hold NULL, numeric or UTC-unrepresentable values.
    The raw value is never included in the error because callers may log it.
    """
    parsed: datetime | None
    if isinstance(value, datetime):
        parsed = value
    elif isinstance(value, str):
        try:
            parsed = datetime.fromisoformat(value)
        except ValueError:
            parsed = None
    else:
        parsed = None
    if parsed is None:
        raise MessageStoreError(
            "Message database contains an invalid timestamp"
        ) from None
    try:
        _normalize_utc(parsed)
    except (OverflowError, ValueError):
        raise MessageStoreError(
            "Message database contains an invalid timestamp"
        ) from None
    return parsed


def _parse_optional_timestamp(value: object) -> datetime | None:
    """Store an unusable summary timestamp as absent instead of failing."""
    if value is None or value == "":
        return None
    try:
        return _parse_stored_timestamp(value)
    except MessageStoreError:
        return None


_MESSAGE_SELECT = (
    "SELECT messages.timestamp, messages.sender, chats.name, messages.content, "
    "messages.is_from_me, messages.chat_jid, messages.id, messages.media_type "
    "FROM messages JOIN chats ON messages.chat_jid = chats.jid"
)


def _message_from_row(row: tuple) -> Message:
    return Message(
        timestamp=_parse_stored_timestamp(row[0]),
        sender=row[1],
        chat_name=row[2],
        content=row[3],
        is_from_me=row[4],
        chat_jid=row[5],
        id=row[6],
        media_type=row[7],
    )


def _chat_from_row(row: tuple) -> Chat:
    return Chat(
        jid=row[0],
        name=row[1],
        last_message_time=_parse_optional_timestamp(row[2]),
        last_message=row[3],
        last_sender=row[4],
        last_is_from_me=row[5],
    )


_LATEST_MESSAGE_JOIN = """
    LEFT JOIN messages m ON m.chat_jid = c.jid AND m.id = (
        SELECT m2.id FROM messages m2 WHERE m2.chat_jid = c.jid
        ORDER BY whatsapp_utc_key(m2.timestamp) DESC, m2.id DESC LIMIT 1
    )
"""


def list_messages(
    after: str | None = None,
    before: str | None = None,
    sender_phone_number: str | None = None,
    chat_jid: str | None = None,
    query: str | None = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1,
    message_type: str | None = None,
) -> str:
    """Get messages matching the specified criteria with optional context.

    Dates are compared as UTC instants (naive/date-only values mean UTC) and
    the result order is deterministic for equal timestamps.  Context is always
    restricted to each message's own chat.

    The UTC-key UDF is evaluated per candidate row and has no expression index;
    output is bounded by limit, and R16 owns benchmark/index work.
    """
    _validate_limit(limit)
    _validate_page(page)
    _validate_context("context_before", context_before)
    _validate_context("context_after", context_after)
    if query is not None:
        _validate_search_query(query)

    type_condition = ""
    type_params: list[object] = []
    if message_type is not None:
        type_condition, type_params = _message_type_condition(message_type)

    conn = None
    try:
        conn = open_message_db()
        cursor = conn.cursor()

        query_parts = [_MESSAGE_SELECT]
        where_clauses = []
        params: list[object] = []

        if after:
            where_clauses.append("whatsapp_utc_key(messages.timestamp) > ?")
            params.append(_parse_date_bound(after, "after"))

        if before:
            where_clauses.append("whatsapp_utc_key(messages.timestamp) < ?")
            params.append(_parse_date_bound(before, "before"))

        if sender_phone_number:
            sender_condition, sender_params = _qualified_sender_condition(
                "messages", sender_phone_number
            )
            where_clauses.append(sender_condition)
            params.extend(sender_params)

        if chat_jid:
            where_clauses.append("messages.chat_jid = ?")
            params.append(chat_jid)

        if query:
            where_clauses.append("LOWER(messages.content) LIKE LOWER(?) ESCAPE '\\'")
            params.append(_like_pattern(query))

        if message_type is not None:
            where_clauses.append(type_condition)
            params.extend(type_params)

        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))

        offset = page * limit
        query_parts.append(
            "ORDER BY whatsapp_utc_key(messages.timestamp) DESC, "
            "messages.id DESC, messages.chat_jid DESC"
        )
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])

        cursor.execute(" ".join(query_parts), tuple(params))
        result = [_message_from_row(row) for row in cursor.fetchall()]

        if include_context and result:
            batchable = (
                len(result) > 1
                and context_before >= 0
                and context_after >= 0
                and len({message.chat_jid for message in result})
                <= _CONTEXT_CHAT_BATCH_SIZE
                and all(message.chat_jid and message.id for message in result)
            )
            contexts = None
            if batchable:
                contexts = _load_message_contexts(
                    conn, result, context_before, context_after
                )
            messages_with_context = []
            if contexts is not None:
                for context in contexts:
                    messages_with_context.extend(context.before)
                    messages_with_context.append(context.message)
                    messages_with_context.extend(context.after)
            else:
                for message in result:
                    if not message.id:
                        messages_with_context.append(message)
                        continue
                    context = _load_message_context(
                        conn,
                        message.id,
                        context_before,
                        context_after,
                        chat_jid=message.chat_jid,
                    )
                    messages_with_context.extend(context.before)
                    messages_with_context.append(context.message)
                    messages_with_context.extend(context.after)
            return format_messages_list(
                messages_with_context, show_chat_info=True, cursor=cursor
            )

        return format_messages_list(result, show_chat_info=True, cursor=cursor)

    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def _load_message_context(
    conn: sqlite3.Connection,
    message_id: str,
    before: int,
    after: int,
    chat_jid: str | None = None,
) -> MessageContext:
    cursor = conn.cursor()
    target_params: list[str] = [message_id]
    if chat_jid:
        target_params.append(chat_jid)
        cursor.execute(
            """
            SELECT messages.timestamp, messages.sender, chats.name, messages.content,
                   messages.is_from_me, messages.chat_jid, messages.id, messages.media_type,
                   messages.chat_jid AS target_chat_jid
            FROM messages JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.id = ? AND messages.chat_jid = ? LIMIT 2
            """,
            tuple(target_params),
        )
    else:
        cursor.execute(
            """
            SELECT messages.timestamp, messages.sender, chats.name, messages.content,
                   messages.is_from_me, messages.chat_jid, messages.id, messages.media_type,
                   messages.chat_jid AS target_chat_jid
            FROM messages JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.id = ? LIMIT 2
            """,
            tuple(target_params),
        )
    rows = cursor.fetchall()
    if not rows:
        suffix = f" in chat {chat_jid}" if chat_jid else ""
        raise ValueError(f"Message with ID {message_id} not found{suffix}")
    if len(rows) > 1:
        raise ValueError(
            f"Message ID {message_id} exists in multiple chats; provide chat_jid"
        )

    target_row = rows[0]
    target_key = _whatsapp_utc_key(target_row[0])
    if target_key is None:
        raise ValueError(f"Message with ID {message_id} has an invalid timestamp")
    target = _message_from_row(target_row)
    target_chat_jid = target.chat_jid

    cursor.execute(
        """
        SELECT messages.timestamp, messages.sender, chats.name, messages.content,
               messages.is_from_me, messages.chat_jid, messages.id, messages.media_type
        FROM messages JOIN chats ON messages.chat_jid = chats.jid
        WHERE messages.chat_jid = ?
          AND (whatsapp_utc_key(messages.timestamp) < ?
               OR (whatsapp_utc_key(messages.timestamp) = ? AND messages.id < ?))
        ORDER BY whatsapp_utc_key(messages.timestamp) DESC, messages.id DESC
        LIMIT ?
        """,
        (target_chat_jid, target_key, target_key, target.id, before),
    )
    before_messages = [_message_from_row(row) for row in cursor.fetchall()]

    cursor.execute(
        """
        SELECT messages.timestamp, messages.sender, chats.name, messages.content,
               messages.is_from_me, messages.chat_jid, messages.id, messages.media_type
        FROM messages JOIN chats ON messages.chat_jid = chats.jid
        WHERE messages.chat_jid = ?
          AND (whatsapp_utc_key(messages.timestamp) > ?
               OR (whatsapp_utc_key(messages.timestamp) = ? AND messages.id > ?))
        ORDER BY whatsapp_utc_key(messages.timestamp) ASC, messages.id ASC
        LIMIT ?
        """,
        (target_chat_jid, target_key, target_key, target.id, after),
    )
    after_messages = [_message_from_row(row) for row in cursor.fetchall()]

    return MessageContext(message=target, before=before_messages, after=after_messages)


def _load_message_contexts(
    conn: sqlite3.Connection,
    messages: list[Message],
    before: int,
    after: int,
) -> list[MessageContext] | None:
    """Load context for a page with one ranked scan per affected chat.

    Each affected chat is assigned chronological positions once, then one
    bounded join selects only the target rows and their requested neighbors.
    The temporary tables live in SQLite's temp store; the message database is
    still opened read-only and is never written.  ``None`` means the page is
    not batchable because it exceeded the explicit ranked-row cap or contains
    legacy NULL message ids; callers must use the per-target path instead.
    """
    chat_jids = list(dict.fromkeys(message.chat_jid for message in messages))
    cursor = conn.cursor()

    cursor.execute(
        """
        CREATE TEMP TABLE _r16_context_chats (
            chat_jid TEXT PRIMARY KEY
        )
        """
    )
    cursor.executemany(
        "INSERT INTO _r16_context_chats (chat_jid) VALUES (?)",
        [(chat_jid,) for chat_jid in chat_jids],
    )
    cursor.execute(
        """
        SELECT COUNT(*), MAX(id IS NULL) FROM messages
        WHERE chat_jid IN (SELECT chat_jid FROM _r16_context_chats)
        """
    )
    row_count, has_null_ids = cursor.fetchone()
    if row_count > _CONTEXT_MAX_RANKED_ROWS or has_null_ids:
        return None
    cursor.execute(
        """
        CREATE TEMP TABLE _r16_context_positions (
            chat_jid TEXT NOT NULL,
            id TEXT NOT NULL,
            position INTEGER NOT NULL,
            PRIMARY KEY (chat_jid, id)
        )
        """
    )
    cursor.execute(
        """
        INSERT INTO _r16_context_positions (chat_jid, id, position)
        SELECT chat_jid, id, position
        FROM (
            SELECT chat_jid, id,
                   ROW_NUMBER() OVER (
                       PARTITION BY chat_jid
                       ORDER BY whatsapp_utc_key(timestamp) DESC, id DESC
                   ) AS position
            FROM messages
            WHERE chat_jid IN (SELECT chat_jid FROM _r16_context_chats)
              AND whatsapp_utc_key(timestamp) IS NOT NULL
        )
        LIMIT ?
        """,
        (_CONTEXT_MAX_RANKED_ROWS + 1,),
    )
    if cursor.rowcount > _CONTEXT_MAX_RANKED_ROWS:
        return None
    cursor.execute(
        "CREATE INDEX _r16_context_positions_rank "
        "ON _r16_context_positions(chat_jid, position)"
    )
    cursor.execute(
        """
        CREATE TEMP TABLE _r16_context_targets (
            target_order INTEGER PRIMARY KEY,
            chat_jid TEXT NOT NULL,
            id TEXT NOT NULL
        )
        """
    )
    cursor.executemany(
        "INSERT INTO _r16_context_targets (target_order, chat_jid, id) "
        "VALUES (?, ?, ?)",
        [
            (order, message.chat_jid, message.id)
            for order, message in enumerate(messages)
        ],
    )
    cursor.execute(
        """
        SELECT t.target_order, tp.position AS target_position, p.position,
               messages.timestamp, messages.sender, chats.name, messages.content,
               messages.is_from_me, messages.chat_jid, messages.id, messages.media_type
        FROM _r16_context_targets t
        JOIN _r16_context_positions tp
          ON tp.chat_jid = t.chat_jid AND tp.id = t.id
        JOIN _r16_context_positions p ON p.chat_jid = t.chat_jid
        JOIN messages
          ON messages.chat_jid = p.chat_jid AND messages.id = p.id
        JOIN chats ON chats.jid = messages.chat_jid
        WHERE p.position BETWEEN tp.position - ? AND tp.position + ?
        ORDER BY t.target_order, p.position
        """,
        (after, before),
    )

    rows_by_target: dict[int, list[tuple]] = {}
    for row in cursor.fetchall():
        rows_by_target.setdefault(row[0], []).append(row)

    contexts: list[MessageContext] = []
    for order, message in enumerate(messages):
        rows = rows_by_target.get(order)
        if not rows:
            contexts.append(
                _load_message_context(
                    conn, message.id, before, after, chat_jid=message.chat_jid
                )
            )
            continue

        target_position = rows[0][1]
        before_messages: list[Message] = []
        after_messages: list[Message] = []
        target: Message | None = None
        for _, _, position, *message_row in rows:
            context_message = _message_from_row(tuple(message_row))
            if position < target_position:
                after_messages.append(context_message)
            elif position > target_position:
                before_messages.append(context_message)
            else:
                target = context_message

        if target is None:
            contexts.append(
                _load_message_context(
                    conn, message.id, before, after, chat_jid=message.chat_jid
                )
            )
            continue

        after_messages.reverse()
        contexts.append(
            MessageContext(message=target, before=before_messages, after=after_messages)
        )

    return contexts


def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5,
    chat_jid: str | None = None,
) -> MessageContext:
    """Get context around a specific message.

    Pass chat_jid when a message ID exists in more than one chat; without it an
    ambiguous ID fails instead of silently choosing an arbitrary chat.
    """
    _validate_context("before", before)
    _validate_context("after", after)
    conn = None
    try:
        conn = open_message_db()
        return _load_message_context(conn, message_id, before, after, chat_jid=chat_jid)
    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def list_chats(
    query: str | None = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active",
) -> list[Chat]:
    """Get chats matching the specified criteria.

    The last row is selected deterministically, so a summary timestamp that
    matches several messages can never duplicate a chat or pick an arbitrary
    row.
    """
    _validate_limit(limit)
    _validate_page(page)
    if query is not None:
        _validate_search_query(query)
    conn = None
    try:
        conn = open_message_db()
        cursor = conn.cursor()

        if include_last_message:
            query_parts = [
                """
                SELECT c.jid, c.name, COALESCE(m.timestamp, c.last_message_time) AS last_message_time,
                       m.content AS last_message, m.sender AS last_sender,
                       m.is_from_me AS last_is_from_me
                FROM chats c
                """,
                _LATEST_MESSAGE_JOIN,
            ]
        else:
            query_parts = [
                """
                SELECT c.jid, c.name, c.last_message_time AS last_message_time,
                       NULL AS last_message, NULL AS last_sender,
                       NULL AS last_is_from_me
                FROM chats c
                """
            ]

        where_clauses = []
        params: list[object] = []
        if query:
            where_clauses.append(
                "(LOWER(c.name) LIKE LOWER(?) ESCAPE '\\' OR c.jid LIKE ? ESCAPE '\\')"
            )
            pattern = _like_pattern(query)
            params.extend([pattern, pattern])
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))

        if sort_by == "last_active":
            if include_last_message:
                order_by = (
                    "whatsapp_utc_key(COALESCE(m.timestamp, c.last_message_time)) "
                    "DESC, c.jid ASC"
                )
            else:
                order_by = "whatsapp_utc_key(c.last_message_time) DESC, c.jid ASC"
        else:
            order_by = "c.name ASC, c.jid ASC"
        query_parts.append("ORDER BY " + order_by)
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, page * limit])

        cursor.execute(" ".join(query_parts), tuple(params))
        return [_chat_from_row(row) for row in cursor.fetchall()]

    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def search_contacts(query: str) -> list[Contact]:
    """Search contacts by name or phone number."""
    _validate_search_query(query)
    conn = None
    try:
        conn = open_message_db()
        cursor = conn.cursor()

        search_pattern = _like_pattern(query)

        cursor.execute(
            """
            SELECT DISTINCT jid, name
            FROM chats
            WHERE (LOWER(name) LIKE LOWER(?) ESCAPE '\\'
                   OR LOWER(jid) LIKE LOWER(?) ESCAPE '\\')
              AND jid NOT LIKE '%@g.us'
            ORDER BY name, jid
            LIMIT 50
            """,
            (search_pattern, search_pattern),
        )

        return [
            Contact(
                phone_number=_phone_from_jid(contact_data[0]),
                name=contact_data[1],
                jid=contact_data[0],
            )
            for contact_data in cursor.fetchall()
        ]

    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> list[Chat]:
    """Get all chats involving the contact.

    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    _validate_limit(limit)
    _validate_page(page)
    conn = None
    try:
        identity = _contact_identity(jid)
        if identity is None:
            return []
        kind, user, direct_jid = identity
        legacy_user = user if kind == "pn" else ""
        legacy_chat = direct_jid if kind == "pn" else ""

        conn = open_message_db()
        cursor = conn.cursor()
        query = """
            SELECT c.jid, c.name,
                   COALESCE(m.timestamp, c.last_message_time) AS last_message_time,
                   m.content AS last_message, m.sender AS last_sender,
                   m.is_from_me AS last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON m.chat_jid = c.jid AND m.id = (
                SELECT m2.id FROM messages m2 WHERE m2.chat_jid = c.jid
                ORDER BY whatsapp_utc_key(m2.timestamp) DESC, m2.id DESC LIMIT 1
            )
            WHERE c.jid = ?
               OR (c.jid LIKE '%@g.us' AND EXISTS (
                    SELECT 1 FROM messages gm
                    WHERE gm.chat_jid = c.jid
                      AND (gm.sender = ?
                           OR (gm.sender = ? AND gm.chat_jid = ? AND gm.is_from_me = 0))
               ))
            ORDER BY whatsapp_utc_key(COALESCE(m.timestamp, c.last_message_time)) DESC,
                     c.jid ASC
            LIMIT ? OFFSET ?
        """
        cursor.execute(
            query,
            (direct_jid, direct_jid, legacy_user, legacy_chat, limit, page * limit),
        )
        return [_chat_from_row(row) for row in cursor.fetchall()]

    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def get_last_interaction(jid: str) -> str | None:
    """Get most recent message involving the contact."""
    conn = None
    try:
        identity = _contact_identity(jid)
        if identity is None:
            return None
        kind, user, direct_jid = identity
        legacy_user = user if kind == "pn" else ""
        legacy_chat = direct_jid if kind == "pn" else ""

        conn = open_message_db()
        cursor = conn.cursor()
        cursor.execute(
            """
            SELECT m.timestamp, m.sender, c.name, m.content, m.is_from_me,
                   c.jid, m.id, m.media_type
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE c.jid = ?
               OR (c.jid LIKE '%@g.us'
                   AND (m.sender = ?
                        OR (m.sender = ? AND m.chat_jid = ? AND m.is_from_me = 0)))
            ORDER BY whatsapp_utc_key(m.timestamp) DESC, m.id DESC, m.chat_jid DESC
            LIMIT 1
            """,
            (direct_jid, direct_jid, legacy_user, legacy_chat),
        )
        msg_data = cursor.fetchone()
        if not msg_data:
            return None

        return format_message(_message_from_row(msg_data), cursor=cursor)

    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def get_chat(chat_jid: str, include_last_message: bool = True) -> Chat | None:
    """Get chat metadata by JID."""
    conn = None
    try:
        conn = open_message_db()
        cursor = conn.cursor()
        if include_last_message:
            cursor.execute(
                """
                SELECT c.jid, c.name,
                       COALESCE(m.timestamp, c.last_message_time) AS last_message_time,
                       m.content AS last_message, m.sender AS last_sender,
                       m.is_from_me AS last_is_from_me
                FROM chats c
                LEFT JOIN messages m ON m.chat_jid = c.jid AND m.id = (
                    SELECT m2.id FROM messages m2 WHERE m2.chat_jid = c.jid
                    ORDER BY whatsapp_utc_key(m2.timestamp) DESC, m2.id DESC LIMIT 1
                )
                WHERE c.jid = ?
                """,
                (chat_jid,),
            )
        else:
            cursor.execute(
                """
                SELECT c.jid, c.name, c.last_message_time,
                       NULL, NULL, NULL
                FROM chats c WHERE c.jid = ?
                """,
                (chat_jid,),
            )

        chat_data = cursor.fetchone()
        if not chat_data:
            return None
        return _chat_from_row(chat_data)

    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def get_direct_chat_by_contact(sender_phone_number: str) -> Chat | None:
    """Get the exact direct chat for a contact identifier."""
    conn = None
    try:
        direct_jid = _direct_jid(sender_phone_number)
        if direct_jid is None:
            return None

        conn = open_message_db()
        cursor = conn.cursor()
        cursor.execute(
            """
            SELECT c.jid, c.name,
                   COALESCE(m.timestamp, c.last_message_time) AS last_message_time,
                   m.content AS last_message, m.sender AS last_sender,
                   m.is_from_me AS last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON m.chat_jid = c.jid AND m.id = (
                SELECT m2.id FROM messages m2 WHERE m2.chat_jid = c.jid
                ORDER BY whatsapp_utc_key(m2.timestamp) DESC, m2.id DESC LIMIT 1
            )
            WHERE c.jid = ?
            LIMIT 1
            """,
            (direct_jid,),
        )

        chat_data = cursor.fetchone()
        if not chat_data:
            return None
        return _chat_from_row(chat_data)

    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


_BRIDGE_MESSAGE_ID = re.compile(r"[A-Za-z0-9._:-]{1,128}")
_REPLY_TARGET = re.compile(r"[A-Za-z0-9._:-]{1,128}")
_GROUP_MENTION_UNAVAILABLE = "Group mention target is not available"


_POLICY_MAX_BYTES = 64 * 1024
_POLICY_KEY_RE = re.compile(r"^[A-Z_][A-Z0-9_]*$")
_APPROVAL_ID_RE = re.compile(r"^apr_[0-9a-f]{16}$")


def _load_runtime_policy() -> dict[str, str] | None:
    """Read WHATSAPP_MCP_ENV_FILE live per call, failing closed on any security error."""
    env_path = os.getenv("WHATSAPP_MCP_ENV_FILE", "").strip()
    if not env_path:
        return None
    if not os.path.isabs(env_path):
        return {}
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
    try:
        fd = os.open(env_path, flags)
    except OSError:
        return {}
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            return {}
        if hasattr(os, "geteuid") and st.st_uid != os.geteuid():
            return {}
        if (st.st_mode & 0o077) != 0:
            return {}
        if st.st_size > _POLICY_MAX_BYTES:
            return {}
        with os.fdopen(fd, "rb", closefd=False) as handle:
            raw = handle.read(_POLICY_MAX_BYTES + 1)
    except OSError:
        return {}
    finally:
        try:
            os.close(fd)
        except OSError:
            pass
    if len(raw) > _POLICY_MAX_BYTES:
        return {}
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError:
        return {}
    values: dict[str, str] = {}
    for raw_line in text.splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        if "=" not in line:
            return {}
        key, val = line.split("=", 1)
        key = key.strip()
        val = val.strip()
        if not _POLICY_KEY_RE.fullmatch(key):
            return {}
        if any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in val):
            return {}
        values[key] = val
    return values


def _policy_get(policy: dict[str, str] | None, key: str, default: str = "") -> str:
    if policy is None:
        return os.getenv(key, default)
    return policy.get(key, default)


def _recipient_allowed_or_queueable(
    policy: dict[str, str] | None,
    recipient: str,
    pattern: re.Pattern[str],
    allow_queue: bool = True,
) -> bool:
    if not pattern.fullmatch(recipient):
        return False
    allowed = _policy_get(policy, "WHATSAPP_MCP_ALLOWED_RECIPIENTS", "").split(",")
    if any(recipient == entry.strip() for entry in allowed):
        return True
    return allow_queue and _policy_get(policy, "WHATSAPP_MCP_APPROVAL_QUEUE") == "1"


def _pending_approval_id(response: requests.Response) -> str | None:
    if response.status_code != 202:
        return None
    try:
        result = response.json()
    except ValueError:
        return None
    if not isinstance(result, dict) or result.get("status") != "pending_approval":
        return None
    approval_id = result.get("approval_id")
    if not isinstance(approval_id, str) or not _APPROVAL_ID_RE.fullmatch(approval_id):
        return None
    return approval_id


def _pending_approval_message(response: requests.Response) -> str | None:
    approval_id = _pending_approval_id(response)
    if approval_id is None:
        return None
    return (
        f"Pending approval ({approval_id}). "
        f"Run: whatsapp-ops approve {approval_id} (or add --allow to trust this contact)"
    )


def _bridge_message_id(value: object) -> str | None:
    """Return the bridge message id only when it is a bounded opaque token.

    The bridge is trusted for delivery, not for shape: anything missing,
    non-textual, control-bearing or oversized is dropped so it never reaches a
    tool result.
    """
    if not isinstance(value, str) or not _BRIDGE_MESSAGE_ID.fullmatch(value):
        return None
    return value


_IDEMPOTENCY_KEY_RE = re.compile(r"[A-Za-z0-9_-]{16,64}")

SendStatus = Literal[
    "sent",
    "pending_approval",
    "rejected",
    "unknown_delivery",
    "in_progress",
]


class TextSendOutcome(TypedDict):
    success: bool
    message: str
    status: SendStatus
    message_id: str | None
    approval_id: str | None


def _text_send_outcome(
    success: bool,
    message: str,
    status: SendStatus,
    message_id: str | None = None,
    approval_id: str | None = None,
) -> TextSendOutcome:
    return {
        "success": success,
        "message": message,
        "status": status,
        "message_id": message_id,
        "approval_id": approval_id,
    }


def send_message_structured(
    recipient: str,
    message: str,
    reply_to_message_id: str | None = None,
    mention_all: bool = False,
    idempotency_key: str | None = None,
) -> TextSendOutcome:
    policy = _load_runtime_policy()
    if _policy_get(policy, "WHATSAPP_MCP_ENABLE_TEXT_SEND") != "1":
        return _text_send_outcome(False, "Text sending is disabled", "rejected")
    if not isinstance(mention_all, bool):
        return _text_send_outcome(False, "Invalid mention-all flag", "rejected")
    if mention_all and not _GROUP_JID.fullmatch(recipient):
        return _text_send_outcome(
            False, "Mention-all requires a group recipient", "rejected"
        )
    if not _recipient_allowed_or_queueable(policy, recipient, _REACTION_CHAT_JID):
        return _text_send_outcome(False, "Recipient is not allowed", "rejected")
    token = _policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN")
    if not re.fullmatch(r"[0-9a-fA-F]{64}", token):
        return _text_send_outcome(
            False, "Bridge credential is not configured", "rejected"
        )
    if not message.strip():
        return _text_send_outcome(False, "Message is required", "rejected")
    if reply_to_message_id is not None and not _REPLY_TARGET.fullmatch(
        reply_to_message_id
    ):
        return _text_send_outcome(False, "Invalid reply target", "rejected")
    if idempotency_key is not None and (
        not isinstance(idempotency_key, str)
        or not _IDEMPOTENCY_KEY_RE.fullmatch(idempotency_key)
    ):
        return _text_send_outcome(False, "Invalid idempotency key", "rejected")
    payload: dict[str, str | bool] = {"recipient": recipient, "message": message}
    if reply_to_message_id is not None:
        payload["reply_to_message_id"] = reply_to_message_id
    if mention_all:
        payload["mention_all"] = True
    headers = {"Authorization": f"Bearer {token}"}
    if idempotency_key is not None:
        headers["Idempotency-Key"] = idempotency_key

    try:
        with requests.Session() as session:
            session.trust_env = (
                False
            )
            response = session.post(
                f"{WHATSAPP_API_BASE_URL}/send",
                json=payload,
                headers=headers,
                allow_redirects=False,
                timeout=(3, 32),
            )
    except requests.RequestException:
        return _text_send_outcome(
            False, "Bridge request failed; delivery may be unknown", "unknown_delivery"
        )
    approval_id = _pending_approval_id(response)
    if approval_id is not None:
        return _text_send_outcome(
            False,
            f"Pending approval ({approval_id}). "
            f"Run: whatsapp-ops approve {approval_id} (or add --allow to trust this contact)",
            "pending_approval",
            approval_id=approval_id,
        )
    if response.status_code == 429:
        try:
            result = response.json()
        except ValueError:
            result = None
        if isinstance(result, dict) and result.get("status") == "idempotency_full":
            return _text_send_outcome(
                False, "Idempotency capacity is full", "rejected"
            )
        return _text_send_outcome(False, "Too many pending approvals", "rejected")
    if response.status_code == 404 and reply_to_message_id is not None:
        return _text_send_outcome(False, "Reply target not found", "rejected")
    if response.status_code == 409:
        try:
            result = response.json()
        except ValueError:
            result = None
        if isinstance(result, dict) and result.get("success") is False:
            status = result.get("status")
            if status == "in_progress":
                return _text_send_outcome(
                    False, "Message send is already in progress", "in_progress"
                )
            if status == "idempotency_conflict":
                return _text_send_outcome(
                    False, "Idempotency key conflict", "rejected"
                )
            if result.get("message") == _GROUP_MENTION_UNAVAILABLE:
                return _text_send_outcome(
                    False, _GROUP_MENTION_UNAVAILABLE, "rejected"
                )
        return _text_send_outcome(
            False, "Reply target is not eligible", "rejected"
        )
    if 400 <= response.status_code < 500:
        return _text_send_outcome(
            False, f"Bridge rejected the send (HTTP {response.status_code})", "rejected"
        )
    if response.status_code != 200:
        if response.status_code == 502:
            try:
                result = response.json()
            except ValueError:
                result = None
            if (
                isinstance(result, dict)
                and result.get("success") is False
                and result.get("message") == "Not connected to WhatsApp"
            ):
                return _text_send_outcome(
                    False, "Not connected to WhatsApp", "rejected"
                )
        return _text_send_outcome(
            False,
            f"Bridge failed to confirm delivery (HTTP {response.status_code}); delivery may be unknown",
            "unknown_delivery",
        )
    try:
        result = response.json()
    except ValueError:
        return _text_send_outcome(
            False, "Invalid bridge response; delivery may be unknown", "unknown_delivery"
        )
    if isinstance(result, dict) and result.get("success") is True:
        return _text_send_outcome(
            True,
            "Message sent",
            "sent",
            message_id=_bridge_message_id(result.get("message_id")),
        )
    return _text_send_outcome(
        False, "Bridge did not confirm the send; delivery may be unknown", "unknown_delivery"
    )


def send_message(
    recipient: str,
    message: str,
    reply_to_message_id: str | None = None,
    mention_all: bool = False,
    idempotency_key: str | None = None,
) -> tuple[bool, str, str | None]:
    outcome = send_message_structured(
        recipient, message, reply_to_message_id, mention_all, idempotency_key
    )
    return outcome["success"], outcome["message"], outcome["message_id"]


_REACTION_CHAT_JID = re.compile(r"(?:[0-9]+@s\.whatsapp\.net|[0-9]+(?:-[0-9]+)?@g\.us)")
_REACTION_MAX_EMOJI_BYTES = 64
_REACTION_TARGET_INELIGIBLE_MARKER = "Message target is not eligible"


def _valid_reaction_emoji(emoji: str) -> bool:
    if not isinstance(emoji, str) or not emoji.strip():
        return False
    try:
        encoded = emoji.encode("utf-8")
    except UnicodeEncodeError:
        return False
    if len(encoded) > _REACTION_MAX_EMOJI_BYTES:
        return False
    for char in emoji:
        category = unicodedata.category(char)
        if category in ("Cc", "Cs", "Co", "Cn"):
            return False
        if (
            category == "Cf"
            and ord(char) != 0x200D
            and not 0xE0020 <= ord(char) <= 0xE007F
        ):
            return False
    return True


def send_reaction(chat_jid: str, message_id: str, emoji: str) -> tuple[bool, str]:
    policy = _load_runtime_policy()
    if _policy_get(policy, "WHATSAPP_MCP_ENABLE_REACTION_SEND") != "1":
        return False, "Reactions are disabled"
    if not _recipient_allowed_or_queueable(policy, chat_jid, _REACTION_CHAT_JID):
        return False, "Recipient is not allowed"
    token = _policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN")
    if not re.fullmatch(r"[0-9a-fA-F]{64}", token):
        return False, "Bridge credential is not configured"
    target_id = message_id.strip()
    if not _valid_action_message_id(target_id):
        return False, "Message id is required"
    if not _valid_reaction_emoji(emoji):
        return False, "Invalid emoji"

    try:
        with requests.Session() as session:
            session.trust_env = (
                False
            )
            response = session.post(
                f"{WHATSAPP_API_BASE_URL}/react",
                json={"chat_jid": chat_jid, "message_id": target_id, "emoji": emoji},
                headers={"Authorization": f"Bearer {token}"},
                allow_redirects=False,
                timeout=(3, 32),
            )
    except requests.RequestException:
        return False, "Bridge request failed; delivery may be unknown"
    pending = _pending_approval_message(response)
    if pending is not None:
        return False, pending
    if response.status_code == 429:
        return False, "Too many pending approvals"
    if response.status_code == 404:
        return False, "Message target not found"
    if response.status_code == 409:
        body = getattr(response, "text", None)
        if isinstance(body, str) and _REACTION_TARGET_INELIGIBLE_MARKER in body:
            return False, _REACTION_TARGET_INELIGIBLE_MARKER
        return False, "Message target identity is not verified"
    if 400 <= response.status_code < 500:
        return False, f"Bridge rejected the reaction (HTTP {response.status_code})"
    if response.status_code != 200:
        return (
            False,
            f"Bridge failed to confirm reaction (HTTP {response.status_code}); delivery may be unknown",
        )
    try:
        result = response.json()
    except ValueError:
        return False, "Invalid bridge response; delivery may be unknown"
    if isinstance(result, dict) and result.get("success") is True:
        return True, "Reaction sent"
    return False, "Bridge did not confirm the reaction; delivery may be unknown"


def _media_path_is_valid(media_path: object) -> bool:
    if not isinstance(media_path, str) or not media_path or len(media_path) > 4096:
        return False
    if media_path.startswith("/") or "\\" in media_path or ":" in media_path:
        return False
    if any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in media_path):
        return False
    parts = media_path.split("/")
    return all(part not in ("", ".", "..") for part in parts)


_MEDIA_BRIDGE_MESSAGES = frozenset(
    {
        "Invalid media path",
        "Media file is empty",
        "Media file is too large",
        "Unsupported or invalid media file",
        "Invalid media type",
        "Invalid audio file",
        "Media upload failed; delivery may be unknown",
        "WhatsApp send failed; delivery may be unknown",
        "Media sending is disabled",
        "Media downloads are disabled",
        "Invalid caption",
        "Caption requires media_path",
        "Captions are not supported for audio",
    }
)


def _media_bridge_message(response: requests.Response, fallback: str) -> str:
    try:
        result = response.json()
    except ValueError:
        result = None
    if (
        isinstance(result, dict)
        and isinstance(result.get("message"), str)
        and result["message"] in _MEDIA_BRIDGE_MESSAGES
    ):
        return result["message"]
    body = getattr(response, "text", "")
    if isinstance(body, str) and body.strip() in _MEDIA_BRIDGE_MESSAGES:
        return body.strip()
    return fallback


_MAX_MEDIA_CAPTION_RUNES = 1024
_MAX_MEDIA_CAPTION_BYTES = 4096


def _media_caption_is_valid(caption: str) -> bool:
    if len(caption) > _MAX_MEDIA_CAPTION_RUNES:
        return False
    try:
        encoded = caption.encode("utf-8")
    except UnicodeEncodeError:
        return False
    if len(encoded) > _MAX_MEDIA_CAPTION_BYTES:
        return False
    return all(
        ch in ("\n", "\t") or ord(ch) >= 0x20 and ord(ch) != 0x7F for ch in caption
    )


def _send_media(
    recipient: str,
    media_path: str,
    media_type: str | None,
    caption: str | None = None,
) -> tuple[bool, str]:
    policy = _load_runtime_policy()
    if _policy_get(policy, "WHATSAPP_MCP_ENABLE_MEDIA_SEND") != "1":
        return False, "Media sending is disabled"
    if not _recipient_allowed_or_queueable(policy, recipient, _REACTION_CHAT_JID):
        return False, "Recipient is not allowed"
    token = _policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN")
    if not re.fullmatch(r"[0-9a-fA-F]{64}", token):
        return False, "Bridge credential is not configured"
    if not _media_path_is_valid(media_path):
        return False, "Invalid media path"
    if caption is not None:
        if not _media_caption_is_valid(caption):
            return False, "Invalid caption"
        if media_type == "audio":
            return False, "Captions are not supported for audio"
    payload: dict[str, str] = {"recipient": recipient, "media_path": media_path}
    if media_type is not None:
        payload["media_type"] = media_type
    if caption is not None:
        payload["caption"] = caption
    try:
        with requests.Session() as session:
            session.trust_env = (
                False
            )
            response = session.post(
                f"{WHATSAPP_API_BASE_URL}/send",
                json=payload,
                headers={"Authorization": f"Bearer {token}"},
                allow_redirects=False,
                timeout=(3, 32),
            )
    except requests.RequestException:
        return False, "Bridge request failed; delivery may be unknown"
    pending = _pending_approval_message(response)
    if pending is not None:
        return False, pending
    if response.status_code == 429:
        return False, "Too many pending approvals"
    if response.status_code == 413:
        return False, "Media file is too large"
    if response.status_code == 403:
        return False, "Media sending is disabled"
    if 400 <= response.status_code < 500:
        detail = _media_bridge_message(response, "Media file was rejected")
        return False, detail
    if response.status_code == 502:
        detail = _media_bridge_message(response, "")
        if detail:
            return False, detail
    if response.status_code != 200:
        return (
            False,
            f"Bridge failed to confirm delivery (HTTP {response.status_code}); delivery may be unknown",
        )
    try:
        result = response.json()
    except ValueError:
        return False, "Invalid bridge response; delivery may be unknown"
    if isinstance(result, dict) and result.get("success") is True:
        return True, "Media sent"
    return False, "Bridge did not confirm the send; delivery may be unknown"


_ACTION_CHAT_JID = _REACTION_CHAT_JID
_ACTION_MAX_MESSAGE_BYTES = 4096
_ACTION_MAX_IDS = 50
_ACTION_MAX_ID_BYTES = 128


def _valid_action_message_id(value: str) -> bool:
    if not value:
        return False
    try:
        return len(value.encode("utf-8")) <= _ACTION_MAX_ID_BYTES
    except UnicodeEncodeError:
        return False


def _action_recipient_allowed(
    chat_jid: str, policy: dict[str, str] | None = None
) -> bool:
    return _recipient_allowed_or_queueable(policy, chat_jid, _ACTION_CHAT_JID)


def _post_action(
    path: str,
    payload: dict[str, Any],
    action: str,
    success_message: str,
    policy: dict[str, str] | None = None,
) -> tuple[bool, str]:
    token = _policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN")
    if not re.fullmatch(r"[0-9a-fA-F]{64}", token):
        return False, "Bridge credential is not configured"
    try:
        with requests.Session() as session:
            session.trust_env = (
                False
            )
            response = session.post(
                f"{WHATSAPP_API_BASE_URL}{path}",
                json=payload,
                headers={"Authorization": f"Bearer {token}"},
                allow_redirects=False,
                timeout=(3, 32),
            )
    except requests.RequestException:
        return False, "Bridge request failed; delivery may be unknown"
    pending = _pending_approval_message(response)
    if pending is not None:
        return False, pending
    if response.status_code == 429:
        return False, "Too many pending approvals"
    if response.status_code == 404:
        return False, "Message target not found"
    if response.status_code == 409:
        return False, "Message target is not eligible"
    if 400 <= response.status_code < 500:
        return False, f"Bridge rejected the {action} (HTTP {response.status_code})"
    if response.status_code != 200:
        return (
            False,
            f"Bridge failed to confirm the {action} (HTTP {response.status_code}); delivery may be unknown",
        )
    try:
        result = response.json()
    except ValueError:
        return False, "Invalid bridge response; delivery may be unknown"
    if isinstance(result, dict) and result.get("success") is True:
        return True, success_message
    return False, f"Bridge did not confirm the {action}; delivery may be unknown"


def edit_message(chat_jid: str, message_id: str, message: str) -> tuple[bool, str]:
    policy = _load_runtime_policy()
    if _policy_get(policy, "WHATSAPP_MCP_ENABLE_MESSAGE_EDIT") != "1":
        return False, "Message editing is disabled"
    if not _action_recipient_allowed(chat_jid, policy):
        return False, "Recipient is not allowed"
    target_id = message_id.strip()
    if not _valid_action_message_id(target_id):
        return False, "Message id is required"
    new_text = message.strip()
    if not new_text:
        return False, "Message is required"
    if len(new_text.encode("utf-8")) > _ACTION_MAX_MESSAGE_BYTES:
        return False, "Message is too long"
    return _post_action(
        "/edit",
        {"chat_jid": chat_jid, "message_id": target_id, "message": new_text},
        "edit",
        "Message edited",
        policy,
    )


def revoke_message(chat_jid: str, message_id: str) -> tuple[bool, str]:
    policy = _load_runtime_policy()
    if _policy_get(policy, "WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE") != "1":
        return False, "Message revocation is disabled"
    if not _action_recipient_allowed(chat_jid, policy):
        return False, "Recipient is not allowed"
    target_id = message_id.strip()
    if not _valid_action_message_id(target_id):
        return False, "Message id is required"
    return _post_action(
        "/revoke",
        {"chat_jid": chat_jid, "message_id": target_id},
        "revocation",
        "Message revoked",
        policy,
    )


def mark_read(chat_jid: str, message_ids: list[str]) -> tuple[bool, str]:
    policy = _load_runtime_policy()
    if _policy_get(policy, "WHATSAPP_MCP_ENABLE_MARK_READ") != "1":
        return False, "Read receipts are disabled"
    if not _action_recipient_allowed(chat_jid, policy):
        return False, "Recipient is not allowed"
    if (
        not isinstance(message_ids, list)
        or not 1 <= len(message_ids) <= _ACTION_MAX_IDS
    ):
        return False, "Invalid message ids"
    deduped: list[str] = []
    seen: set[str] = set()
    for raw in message_ids:
        if not isinstance(raw, str):
            return False, "Invalid message id"
        message_id = raw.strip()
        if not _valid_action_message_id(message_id):
            return False, "Invalid message id"
        if message_id not in seen:
            seen.add(message_id)
            deduped.append(message_id)
    if not deduped:
        return False, "Invalid message ids"
    return _post_action(
        "/mark-read",
        {"chat_jid": chat_jid, "message_ids": deduped},
        "mark-read",
        "Messages marked read",
        policy,
    )


class GroupInfoParticipant(TypedDict):
    jid: str
    is_admin: bool
    is_super_admin: bool


class GroupInfo(TypedDict):
    jid: str
    name: str
    topic: str
    owner_jid: str
    created_at: str
    participant_count: int
    participants: list[GroupInfoParticipant]
    truncated: bool


class GroupInfoResult(TypedDict):
    success: bool
    message: str
    group: NotRequired[GroupInfo | None]


def _group_info_failure(message: str) -> GroupInfoResult:
    return {"success": False, "message": message}


_GROUP_JID = re.compile(r"[0-9]+(?:-[0-9]+)?@g\.us")
_MAX_GROUP_INFO_RESPONSE_BYTES = 64 * 1024
_MAX_GROUP_PARTICIPANTS = 100


def _bounded_group_response(response: requests.Response) -> bytes | None:
    chunks: list[bytes] = []
    total = 0
    try:
        iterator = response.iter_content(chunk_size=8192)
        for chunk in iterator:
            if not isinstance(chunk, (bytes, bytearray)):
                return None
            total += len(chunk)
            if total > _MAX_GROUP_INFO_RESPONSE_BYTES:
                return None
            chunks.append(bytes(chunk))
    except (AttributeError, TypeError, ValueError):
        return None
    return b"".join(chunks)


def _bridge_json_message(raw: bytes) -> str | None:
    try:
        payload = json.loads(raw)
    except (ValueError, UnicodeDecodeError):
        return None
    if isinstance(payload, dict) and isinstance(payload.get("message"), str):
        return payload["message"]
    return None


def _validated_group_info(expected_jid: str, group: object) -> GroupInfo | None:
    if not isinstance(group, dict):
        return None
    text_fields = ("jid", "name", "topic", "owner_jid", "created_at")
    if any(not isinstance(group.get(field), str) for field in text_fields):
        return None
    if group["jid"] != expected_jid:
        return None
    count = group.get("participant_count")
    truncated = group.get("truncated")
    participants = group.get("participants")
    if (
        isinstance(count, bool)
        or not isinstance(count, int)
        or count < 0
        or not isinstance(truncated, bool)
        or not isinstance(participants, list)
        or len(participants) > _MAX_GROUP_PARTICIPANTS
    ):
        return None
    validated: list[GroupInfoParticipant] = []
    for participant in participants:
        if not isinstance(participant, dict):
            return None
        jid = participant.get("jid")
        is_admin = participant.get("is_admin")
        is_super_admin = participant.get("is_super_admin")
        if (
            not isinstance(jid, str)
            or not jid
            or not isinstance(is_admin, bool)
            or not isinstance(is_super_admin, bool)
        ):
            return None
        validated.append(
            {
                "jid": jid,
                "is_admin": is_admin,
                "is_super_admin": is_super_admin,
            }
        )
    return {
        "jid": group["jid"],
        "name": group["name"],
        "topic": group["topic"],
        "owner_jid": group["owner_jid"],
        "created_at": group["created_at"],
        "participant_count": count,
        "participants": validated,
        "truncated": truncated,
    }


def get_group_info(chat_jid: str) -> GroupInfoResult:
    policy = _load_runtime_policy()
    if _policy_get(policy, "WHATSAPP_MCP_ENABLE_GROUP_INFO") != "1":
        return _group_info_failure("Group info is disabled")
    if not _recipient_allowed_or_queueable(
        policy, chat_jid, _GROUP_JID, allow_queue=False
    ):
        return _group_info_failure("Recipient is not allowed")
    token = _policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN")
    if not re.fullmatch(r"[0-9a-fA-F]{64}", token):
        return _group_info_failure("Bridge credential is not configured")

    try:
        with requests.Session() as session:
            session.trust_env = (
                False
            )
            response = session.post(
                f"{WHATSAPP_API_BASE_URL}/group-info",
                json={"chat_jid": chat_jid},
                headers={"Authorization": f"Bearer {token}"},
                allow_redirects=False,
                stream=True,
                timeout=(3, 20),
            )
            try:
                raw = _bounded_group_response(response)
            finally:
                close = getattr(response, "close", None)
                if callable(close):
                    close()
    except requests.RequestException:
        return _group_info_failure("Bridge request failed")
    if raw is None:
        return _group_info_failure("Invalid bridge response")
    if response.status_code == 403:
        bridge_message = _bridge_json_message(raw)
        if bridge_message in {"Group info is disabled", "Recipient is not allowed"}:
            return _group_info_failure(bridge_message)
        return _group_info_failure("Bridge rejected group info (HTTP 403)")
    if 400 <= response.status_code < 500:
        return _group_info_failure(
            f"Bridge rejected group info (HTTP {response.status_code})"
        )
    if response.status_code != 200:
        return _group_info_failure(
            f"Bridge failed to retrieve group info (HTTP {response.status_code})"
        )
    try:
        payload = json.loads(raw)
    except (ValueError, UnicodeDecodeError):
        return _group_info_failure("Invalid bridge response")
    if not isinstance(payload, dict) or payload.get("success") is not True:
        return _group_info_failure("Bridge did not confirm group info")
    group = _validated_group_info(chat_jid, payload.get("group"))
    if group is None:
        return _group_info_failure("Invalid bridge response")
    return {"success": True, "message": "Group info retrieved", "group": group}


class ProfilePictureResult(TypedDict):
    success: bool
    message: str
    jid: NotRequired[str | None]
    has_picture: NotRequired[bool | None]
    status: NotRequired[str | None]
    id: NotRequired[str | None]
    type: NotRequired[str | None]
    direct_path: NotRequired[str | None]


_PROFILE_JID = re.compile(r"(?:[0-9]+@s\.whatsapp\.net|[0-9]+(?:-[0-9]+)?@g\.us)")
_PROFILE_STATUSES = frozenset({"available", "not_set", "unauthorized"})


def _profile_picture_failure(message: str) -> ProfilePictureResult:
    return {"success": False, "message": message}


def _validated_profile_picture(
    expected_jid: str, payload: object
) -> ProfilePictureResult | None:
    if not isinstance(payload, dict) or payload.get("success") is not True:
        return None
    if payload.get("jid") != expected_jid:
        return None
    has_picture = payload.get("has_picture")
    status = payload.get("status")
    if not isinstance(has_picture, bool) or status not in _PROFILE_STATUSES:
        return None
    if status == "available" and not has_picture:
        return None
    if status != "available" and has_picture:
        return None
    result: ProfilePictureResult = {
        "success": True,
        "message": "Profile picture retrieved",
        "jid": expected_jid,
        "has_picture": has_picture,
        "status": status,
    }
    for field in ("id", "type", "direct_path"):
        value = payload.get(field)
        if value is None:
            continue
        if not isinstance(value, str) or len(value) > 4096:
            return None
        if (
            field == "direct_path"
            and value
            and (
                not value.startswith("/")
                or value.startswith("//")
                or ".." in value
                or "://" in value
            )
        ):
            return None
        result[field] = value
    return result


def get_profile_picture(jid: str, preview: bool = True) -> ProfilePictureResult:
    policy = _load_runtime_policy()
    if _policy_get(policy, "WHATSAPP_MCP_ENABLE_PROFILE_PICTURE") != "1":
        return _profile_picture_failure("Profile picture is disabled")
    if not _recipient_allowed_or_queueable(
        policy, jid, _PROFILE_JID, allow_queue=False
    ):
        return _profile_picture_failure("Recipient is not allowed")
    token = _policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN")
    if not re.fullmatch(r"[0-9a-fA-F]{64}", token):
        return _profile_picture_failure("Bridge credential is not configured")

    try:
        with requests.Session() as session:
            session.trust_env = False
            response = session.post(
                f"{WHATSAPP_API_BASE_URL}/profile-picture",
                json={"jid": jid, "preview": preview},
                headers={"Authorization": f"Bearer {token}"},
                allow_redirects=False,
                stream=True,
                timeout=(3, 20),
            )
            try:
                raw = _bounded_group_response(response)
            finally:
                close = getattr(response, "close", None)
                if callable(close):
                    close()
    except requests.RequestException:
        return _profile_picture_failure("Bridge request failed")
    if raw is None:
        return _profile_picture_failure("Invalid bridge response")
    if response.status_code == 403:
        bridge_message = _bridge_json_message(raw)
        if bridge_message in {
            "Profile picture is disabled",
            "Recipient is not allowed",
        }:
            return _profile_picture_failure(bridge_message)
        return _profile_picture_failure("Bridge rejected profile picture (HTTP 403)")
    if 400 <= response.status_code < 500:
        return _profile_picture_failure(
            f"Bridge rejected profile picture (HTTP {response.status_code})"
        )
    if response.status_code != 200:
        return _profile_picture_failure(
            f"Bridge failed to retrieve profile picture (HTTP {response.status_code})"
        )
    try:
        payload = json.loads(raw)
    except (ValueError, UnicodeDecodeError):
        return _profile_picture_failure("Invalid bridge response")
    result = _validated_profile_picture(jid, payload)
    if result is None:
        return _profile_picture_failure("Invalid bridge response")
    return result


def send_file(
    recipient: str, media_path: str, caption: str | None = None
) -> tuple[bool, str]:
    """Send one operator-approved file from the bridge media send directory."""
    return _send_media(recipient, media_path, None, caption)


def send_audio_message(recipient: str, media_path: str) -> tuple[bool, str]:
    """Send one operator-approved Ogg/Opus file as a WhatsApp audio message."""
    return _send_media(recipient, media_path, "audio")


def download_media(message_id: str, chat_jid: str) -> tuple[bool, str, str | None]:
    policy = _load_runtime_policy()
    if _policy_get(policy, "WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD") != "1":
        return False, "Media downloads are disabled", None
    if not _REACTION_CHAT_JID.fullmatch(chat_jid):
        return False, "Invalid chat JID", None
    if not _recipient_allowed_or_queueable(policy, chat_jid, _REACTION_CHAT_JID):
        return False, "Recipient is not allowed", None
    token = _policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN")
    if not re.fullmatch(r"[0-9a-fA-F]{64}", token):
        return False, "Bridge credential is not configured", None
    target_id = message_id.strip() if isinstance(message_id, str) else ""
    if not _REPLY_TARGET.fullmatch(target_id):
        return False, "Invalid message id", None
    try:
        with requests.Session() as session:
            session.trust_env = (
                False
            )
            response = session.post(
                f"{WHATSAPP_API_BASE_URL}/download",
                json={"chat_jid": chat_jid, "message_id": target_id},
                headers={"Authorization": f"Bearer {token}"},
                allow_redirects=False,
                timeout=(3, 32),
            )
    except requests.RequestException:
        return False, "Bridge request failed; media may be unavailable", None
    pending = _pending_approval_message(response)
    if pending is not None:
        return False, pending, None
    if response.status_code == 429:
        return False, "Too many pending approvals", None
    if response.status_code == 404:
        return False, "Message target not found", None
    if response.status_code == 409:
        return False, "Message target is not eligible", None
    if response.status_code == 403:
        return False, "Media downloads are disabled", None
    if 400 <= response.status_code < 500:
        return False, "Invalid media request", None
    if response.status_code != 200:
        return (
            False,
            f"Bridge failed to download media (HTTP {response.status_code})",
            None,
        )
    try:
        result = response.json()
    except ValueError:
        return False, "Invalid bridge response", None
    if not isinstance(result, dict) or result.get("success") is not True:
        return False, "Bridge did not confirm the download", None
    path = result.get("path")
    if not isinstance(path, str) or not path.startswith("/"):
        return False, "Invalid bridge response", None
    return True, "Media downloaded", path
