import calendar
import logging
import os.path
import re
import sqlite3
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path
from time import monotonic
from typing import Optional

import requests

MESSAGES_DB_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', 'whatsapp-bridge', 'store', 'messages.db')
WHATSAPP_API_BASE_URL = "http://127.0.0.1:8080/api"
logger = logging.getLogger(__name__)


class MessageStoreError(RuntimeError):
    pass


def open_message_db() -> sqlite3.Connection:
    data_dir = os.environ.get("WHATSAPP_MCP_DATA_DIR")
    path = Path(data_dir) / "messages.db" if data_dir else Path(MESSAGES_DB_PATH)
    if not path.is_absolute():
        raise sqlite3.OperationalError("WHATSAPP_MCP_DATA_DIR must be absolute")
    deadline = monotonic() + 3
    conn = sqlite3.connect(path.as_uri() + "?mode=ro", uri=True, timeout=1)
    conn.set_progress_handler(lambda: int(monotonic() >= deadline), 1000)
    conn.create_function("whatsapp_epoch_ns", 1, _whatsapp_epoch_ns)
    return conn


_PN_SERVERS = frozenset({"s.whatsapp.net", "c.us"})
_LID_SERVER = "lid"
_NUMERIC_JID = re.compile(r"([0-9]+)(?:@([A-Za-z0-9.-]+))?\Z")
_FRACTION = re.compile(r"[.,]([0-9]+)")


def _normalize_utc(value: datetime) -> datetime:
    if value.tzinfo is None:
        return value.replace(tzinfo=UTC)
    return value.astimezone(UTC)


def _epoch_ns(value: datetime) -> int:
    """Return an exact integer key for UTC nanoseconds.

    A datetime object carries microseconds; ISO text may carry a finer fraction,
    which _whatsapp_epoch_ns parses without losing digits.
    """
    utc = _normalize_utc(value)
    return calendar.timegm(utc.utctimetuple()) * 1_000_000_000 + utc.microsecond * 1_000


def _whatsapp_epoch_ns(value: object) -> int | None:
    """Parse SQLite/bridge ISO text into a UTC nanosecond key.

    The Go bridge can store nanosecond timestamps. Python's datetime parser
    truncates text after microseconds, so the original fractional digits are
    read separately; this keeps ordering and filters exact for stored data.
    """
    if value is None:
        return None
    if isinstance(value, datetime):
        return _epoch_ns(value)
    text = str(value)
    try:
        parsed = datetime.fromisoformat(text)
    except (TypeError, ValueError):
        return None
    fraction = _FRACTION.search(text)
    nanos = int((fraction.group(1) + "000000000")[:9]) if fraction else 0
    seconds = calendar.timegm(_normalize_utc(parsed).utctimetuple())
    return seconds * 1_000_000_000 + nanos


def _parse_date_bound(value: str, field: str) -> int:
    epoch = _whatsapp_epoch_ns(value)
    if epoch is None:
        raise ValueError(
            f"Invalid date format for '{field}': {value}. Please use ISO-8601 format."
        )
    # Naive values, including date-only values, are UTC. Date-only means
    # midnight at the start of that UTC day; filters remain strict.
    return epoch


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

@dataclass
class Message:
    timestamp: datetime
    sender: str
    content: str
    is_from_me: bool
    chat_jid: str
    id: str
    chat_name: Optional[str] = None
    media_type: Optional[str] = None

@dataclass
class Chat:
    jid: str
    name: Optional[str]
    last_message_time: Optional[datetime]
    last_message: Optional[str] = None
    last_sender: Optional[str] = None
    last_is_from_me: Optional[bool] = None

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")

@dataclass
class Contact:
    phone_number: str
    name: Optional[str]
    jid: str

@dataclass
class MessageContext:
    message: Message
    before: list[Message]
    after: list[Message]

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
    parsed = _parse_contact_identifier(sender_jid)
    if not parsed:
        return sender_jid
    user, server = parsed

    lookup_jid = sender_jid
    if server is None:
        if is_from_me or not chat_jid:
            return sender_jid
        chat_identity = _contact_identity(chat_jid)
        if (
            chat_identity is None
            or chat_identity[0] != "pn"
            or chat_identity[1] != user
        ):
            return sender_jid
        lookup_jid = chat_jid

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


def _format_message(
    message: Message,
    show_chat_info: bool,
    cursor: sqlite3.Cursor,
    name_cache: dict[tuple[str, str | None, bool], str],
) -> str:
    output = ""
    if show_chat_info and message.chat_name:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] Chat: {message.chat_name} "
    else:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] "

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
            sender_name = _get_sender_name(
                cursor, message.sender, message.chat_jid, message.is_from_me
            )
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
        name_cache: dict[tuple[str, str | None, bool], str] = {}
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

_MESSAGE_COLUMNS = (
    "messages.timestamp, messages.sender, chats.name, messages.content, "
    "messages.is_from_me, messages.chat_jid, messages.id, messages.media_type"
)
_MESSAGE_SELECT = (
    "SELECT messages.timestamp, messages.sender, chats.name, messages.content, "
    "messages.is_from_me, messages.chat_jid, messages.id, messages.media_type "
    "FROM messages JOIN chats ON messages.chat_jid = chats.jid"
)
_TARGET_MESSAGE_SELECT = (
    "SELECT messages.timestamp, messages.sender, chats.name, messages.content, "
    "messages.is_from_me, messages.chat_jid, messages.id, messages.media_type, "
    "messages.chat_jid AS target_chat_jid "
    "FROM messages JOIN chats ON messages.chat_jid = chats.jid "
    "WHERE messages.id = ? LIMIT 2"
)
_TARGET_MESSAGE_SELECT_CHAT = (
    "SELECT messages.timestamp, messages.sender, chats.name, messages.content, "
    "messages.is_from_me, messages.chat_jid, messages.id, messages.media_type, "
    "messages.chat_jid AS target_chat_jid "
    "FROM messages JOIN chats ON messages.chat_jid = chats.jid "
    "WHERE messages.id = ? AND messages.chat_jid = ? LIMIT 2"
)
_CONTEXT_BEFORE_SQL = (
    "SELECT messages.timestamp, messages.sender, chats.name, messages.content, "
    "messages.is_from_me, messages.chat_jid, messages.id, messages.media_type "
    "FROM messages JOIN chats ON messages.chat_jid = chats.jid "
    "WHERE messages.chat_jid = ? "
    "AND (whatsapp_epoch_ns(messages.timestamp) < ? "
    "OR (whatsapp_epoch_ns(messages.timestamp) = ? AND messages.id < ?)) "
    "ORDER BY whatsapp_epoch_ns(messages.timestamp) DESC, messages.id DESC "
    "LIMIT ?"
)
_CONTEXT_AFTER_SQL = (
    "SELECT messages.timestamp, messages.sender, chats.name, messages.content, "
    "messages.is_from_me, messages.chat_jid, messages.id, messages.media_type "
    "FROM messages JOIN chats ON messages.chat_jid = chats.jid "
    "WHERE messages.chat_jid = ? "
    "AND (whatsapp_epoch_ns(messages.timestamp) > ? "
    "OR (whatsapp_epoch_ns(messages.timestamp) = ? AND messages.id > ?)) "
    "ORDER BY whatsapp_epoch_ns(messages.timestamp) ASC, messages.id ASC "
    "LIMIT ?"
)


def _message_from_row(row: tuple) -> Message:
    return Message(
        timestamp=datetime.fromisoformat(row[0]),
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
        last_message_time=datetime.fromisoformat(row[2]) if row[2] else None,
        last_message=row[3],
        last_sender=row[4],
        last_is_from_me=row[5],
    )


_LATEST_MESSAGE_JOIN = """
    LEFT JOIN messages m ON m.chat_jid = c.jid AND m.id = (
        SELECT m2.id FROM messages m2 WHERE m2.chat_jid = c.jid
        ORDER BY whatsapp_epoch_ns(m2.timestamp) DESC, m2.id DESC LIMIT 1
    )
"""


def list_messages(
    after: Optional[str] = None,
    before: Optional[str] = None,
    sender_phone_number: Optional[str] = None,
    chat_jid: Optional[str] = None,
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1
) -> str:
    """Get messages matching the specified criteria with optional context.

    Dates are compared as UTC instants (naive/date-only values mean UTC) and
    the result order is deterministic for equal timestamps.  Context is always
    restricted to each message's own chat.
    """
    conn = None
    try:
        conn = open_message_db()
        cursor = conn.cursor()

        query_parts = [_MESSAGE_SELECT]
        where_clauses = []
        params: list[object] = []

        if after:
            where_clauses.append("whatsapp_epoch_ns(messages.timestamp) > ?")
            params.append(_parse_date_bound(after, "after"))

        if before:
            where_clauses.append("whatsapp_epoch_ns(messages.timestamp) < ?")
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
            where_clauses.append("LOWER(messages.content) LIKE LOWER(?)")
            params.append(f"%{query}%")

        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))

        offset = page * limit
        query_parts.append(
            "ORDER BY whatsapp_epoch_ns(messages.timestamp) DESC, "
            "messages.id DESC, messages.chat_jid DESC"
        )
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])

        cursor.execute(" ".join(query_parts), tuple(params))
        result = [_message_from_row(row) for row in cursor.fetchall()]

        if include_context and result:
            messages_with_context = []
            for message in result:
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


def _load_message_context(  # noqa: python-sql-injection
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
        # pi-lens-ignore: python-sql-injection -- fixed SQL with bound parameters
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
        # pi-lens-ignore: python-sql-injection -- fixed SQL with bound parameters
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
    target = _message_from_row(target_row)
    target_epoch = _whatsapp_epoch_ns(target_row[0])
    if target_epoch is None:
        raise ValueError(f"Message with ID {message_id} has an invalid timestamp")
    target_chat_jid = target.chat_jid

    cursor.execute(
        """
        SELECT messages.timestamp, messages.sender, chats.name, messages.content,
               messages.is_from_me, messages.chat_jid, messages.id, messages.media_type
        FROM messages JOIN chats ON messages.chat_jid = chats.jid
        WHERE messages.chat_jid = ?
          AND (whatsapp_epoch_ns(messages.timestamp) < ?
               OR (whatsapp_epoch_ns(messages.timestamp) = ? AND messages.id < ?))
        ORDER BY whatsapp_epoch_ns(messages.timestamp) DESC, messages.id DESC
        LIMIT ?
        """,
        (target_chat_jid, target_epoch, target_epoch, target.id, before),
    )
    before_messages = [_message_from_row(row) for row in cursor.fetchall()]

    cursor.execute(
        """
        SELECT messages.timestamp, messages.sender, chats.name, messages.content,
               messages.is_from_me, messages.chat_jid, messages.id, messages.media_type
        FROM messages JOIN chats ON messages.chat_jid = chats.jid
        WHERE messages.chat_jid = ?
          AND (whatsapp_epoch_ns(messages.timestamp) > ?
               OR (whatsapp_epoch_ns(messages.timestamp) = ? AND messages.id > ?))
        ORDER BY whatsapp_epoch_ns(messages.timestamp) ASC, messages.id ASC
        LIMIT ?
        """,
        (target_chat_jid, target_epoch, target_epoch, target.id, after),
    )
    after_messages = [_message_from_row(row) for row in cursor.fetchall()]

    return MessageContext(message=target, before=before_messages, after=after_messages)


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
    conn = None
    try:
        conn = open_message_db()
        return _load_message_context(
            conn, message_id, before, after, chat_jid=chat_jid
        )
    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            conn.close()


def list_chats(
    query: Optional[str] = None,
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
            where_clauses.append("(LOWER(c.name) LIKE LOWER(?) OR c.jid LIKE ?)")
            params.extend([f"%{query}%", f"%{query}%"])
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))

        if sort_by == "last_active":
            if include_last_message:
                order_by = (
                    "whatsapp_epoch_ns(COALESCE(m.timestamp, c.last_message_time)) "
                    "DESC, c.jid ASC"
                )
            else:
                order_by = "whatsapp_epoch_ns(c.last_message_time) DESC, c.jid ASC"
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
    conn = None
    try:
        conn = open_message_db()
        cursor = conn.cursor()
        
        search_pattern = "%" + query + "%"

        cursor.execute(
            """
            SELECT DISTINCT jid, name
            FROM chats
            WHERE (LOWER(name) LIKE LOWER(?) OR LOWER(jid) LIKE LOWER(?))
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
                ORDER BY whatsapp_epoch_ns(m2.timestamp) DESC, m2.id DESC LIMIT 1
            )
            WHERE c.jid = ?
               OR (c.jid LIKE '%@g.us' AND EXISTS (
                    SELECT 1 FROM messages gm
                    WHERE gm.chat_jid = c.jid
                      AND (gm.sender = ?
                           OR (gm.sender = ? AND gm.chat_jid = ? AND gm.is_from_me = 0))
               ))
            ORDER BY whatsapp_epoch_ns(COALESCE(m.timestamp, c.last_message_time)) DESC,
                     c.jid ASC
            LIMIT ? OFFSET ?
        """
        # pi-lens-ignore: python-sql-injection -- fixed SQL with bound parameters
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
            ORDER BY whatsapp_epoch_ns(m.timestamp) DESC, m.id DESC, m.chat_jid DESC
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


def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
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
                    ORDER BY whatsapp_epoch_ns(m2.timestamp) DESC, m2.id DESC LIMIT 1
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


def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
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
                ORDER BY whatsapp_epoch_ns(m2.timestamp) DESC, m2.id DESC LIMIT 1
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

def send_message(recipient: str, message: str) -> tuple[bool, str]:
    if os.getenv("WHATSAPP_MCP_ENABLE_TEXT_SEND") != "1":
        return False, "Text sending is disabled"
    allowed = os.getenv("WHATSAPP_MCP_ALLOWED_RECIPIENTS", "").split(",")
    if not re.fullmatch(r"(?:[0-9]+@s\.whatsapp\.net|[0-9]+(?:-[0-9]+)?@g\.us)", recipient) or not any(
        recipient == entry.strip() for entry in allowed
    ):
        return False, "Recipient is not allowed"
    token = os.getenv("WHATSAPP_MCP_BRIDGE_TOKEN", "")
    if not re.fullmatch(r"[0-9a-fA-F]{64}", token):
        return False, "Bridge credential is not configured"
    if not message.strip():
        return False, "Message is required"

    try:
        with requests.Session() as session:
            session.trust_env = False  # The loopback credential must not go through a proxy.
            response = session.post(
                f"{WHATSAPP_API_BASE_URL}/send",
                json={"recipient": recipient, "message": message},
                headers={"Authorization": f"Bearer {token}"},
                allow_redirects=False,
                timeout=(3, 25),
            )
    except requests.RequestException:
        return False, "Bridge request failed; delivery may be unknown"
    if 400 <= response.status_code < 500:
        return False, f"Bridge rejected the send (HTTP {response.status_code})"
    if response.status_code != 200:
        return False, f"Bridge failed to confirm delivery (HTTP {response.status_code}); delivery may be unknown"
    try:
        result = response.json()
    except ValueError:
        return False, "Invalid bridge response; delivery may be unknown"
    if isinstance(result, dict) and result.get("success") is True:
        return True, "Message sent"
    return False, "Bridge did not confirm the send; delivery may be unknown"

def send_file(recipient: str, media_path: str) -> tuple[bool, str]:
    return False, "Media is disabled"


def send_audio_message(recipient: str, media_path: str) -> tuple[bool, str]:
    return False, "Media is disabled"


def download_media(message_id: str, chat_jid: str) -> Optional[str]:
    return None
