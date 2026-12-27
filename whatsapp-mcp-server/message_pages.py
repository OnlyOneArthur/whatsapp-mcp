"""Keyset-paginated read helpers for the loopback WhatsApp message store.

The helpers never write to the database and never change the legacy message
formatting API.  Ordering is by the exact UTC key, message id, and chat JID.
Pages use opaque, bounded cursors bound to the read direction, chat filter,
and normalized ``after`` bound (for incremental reads).  The cursor always
advances to the last emitted record, including on the last page, so callers
can poll forward for new messages; an empty page echoes its input cursor.

Rows with a null/empty or overlong message id or chat JID, or with a timestamp
that cannot be normalized to a UTC instant, are omitted.  There is no
cross-call snapshot or synchronization guarantee for inserts, edits,
deletions, or revocations that happen between pages.  Results are not
truncated by this module; the MCP wrapper remains responsible for the 64 KiB
result cap.
"""

import base64
import binascii
import contextlib
import hashlib
import hmac
import json
import logging
import re
import sqlite3
from typing import TypedDict

if __package__:
    from . import whatsapp
else:
    import whatsapp

logger = logging.getLogger(__name__)

_MAX_CURSOR = 4096
_MAX_ID = 128
_CURSOR_VERSION = 1
_CURSOR_FIELDS = frozenset({"v", "d", "c", "a", "k", "i", "j"})
_UTC_KEY_RE = re.compile(
    r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{9}Z\Z"
)
_PAGE_OPERATORS = {"asc": ">", "desc": "<"}
_PAGE_ORDERS = {"asc": "ASC", "desc": "DESC"}
_PAGE_VALIDITY = (
    "typeof(messages.id) = 'text'",
    "length(messages.id) BETWEEN 1 AND 128",
    "instr(messages.id, char(0)) = 0",
    "typeof(messages.chat_jid) = 'text'",
    "length(messages.chat_jid) BETWEEN 1 AND 128",
    "instr(messages.chat_jid, char(0)) = 0",
)


class MessageRecord(TypedDict):
    id: str
    chat_jid: str
    sender: str
    text: str
    timestamp: str
    from_me: bool
    media_type: str


class MessagePage(TypedDict):
    messages: list[MessageRecord]
    next_cursor: str | None
    has_more: bool


def _validate_identifier(name: str, value: object) -> None:
    if not isinstance(value, str) or not (1 <= len(value) <= _MAX_ID):
        raise ValueError(f"{name} must be a string between 1 and {_MAX_ID} characters")


def _validate_optional_chat(chat_jid: str | None) -> None:
    if chat_jid is not None:
        _validate_identifier("chat_jid", chat_jid)


def _pairs_without_duplicates(pairs: list[tuple[str, object]]) -> dict[str, object]:
    result: dict[str, object] = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate cursor key")
        result[key] = value
    return result


def _encode_cursor(
    *,
    direction: str,
    chat_jid: str | None,
    after_key: str | None,
    key: str,
    message_id: str,
    record_chat_jid: str,
) -> str:
    if (
        direction not in _PAGE_OPERATORS
        or not isinstance(key, str)
        or _UTC_KEY_RE.fullmatch(key) is None
        or not isinstance(message_id, str)
        or not (1 <= len(message_id) <= _MAX_ID)
        or not isinstance(record_chat_jid, str)
        or not (1 <= len(record_chat_jid) <= _MAX_ID)
        or (chat_jid is not None and not (1 <= len(chat_jid) <= _MAX_ID))
        or (after_key is not None and _UTC_KEY_RE.fullmatch(after_key) is None)
    ):
        raise ValueError("Invalid message cursor")
    try:
        payload = json.dumps(
            {
                "v": _CURSOR_VERSION,
                "d": direction,
                "c": chat_jid,
                "a": after_key,
                "k": key,
                "i": message_id,
                "j": record_chat_jid,
            },
            ensure_ascii=False,
            separators=(",", ":"),
            sort_keys=True,
        ).encode("utf-8")
    except (TypeError, UnicodeEncodeError, ValueError):
        raise ValueError("Invalid message cursor") from None
    raw = (
        len(payload).to_bytes(2, "big")
        + payload
        + hashlib.sha256(payload).digest()
    )
    cursor = base64.urlsafe_b64encode(raw).decode("ascii")
    if len(cursor) > _MAX_CURSOR:
        raise ValueError("Invalid message cursor")
    return cursor


def _decode_cursor(
    cursor: object,
    *,
    direction: str,
    chat_jid: str | None,
    after_key: str | None,
) -> tuple[str, str, str]:
    if (
        not isinstance(cursor, str)
        or not (1 <= len(cursor) <= _MAX_CURSOR)
    ):
        raise ValueError("Invalid message cursor")
    try:
        raw = base64.b64decode(
            cursor.encode("ascii"), altchars=b"-_", validate=True
        )
    except (UnicodeError, ValueError, binascii.Error):
        raise ValueError("Invalid message cursor") from None
    if len(raw) < 2 + 32:
        raise ValueError("Invalid message cursor")
    payload_len = int.from_bytes(raw[:2], "big")
    if payload_len <= 0 or len(raw) != 2 + payload_len + 32:
        raise ValueError("Invalid message cursor")
    payload = raw[2 : 2 + payload_len]
    digest = raw[2 + payload_len :]
    if not hmac.compare_digest(hashlib.sha256(payload).digest(), digest):
        raise ValueError("Invalid message cursor")
    try:
        decoded = json.loads(
            payload.decode("utf-8"),
            object_pairs_hook=_pairs_without_duplicates,
        )
    except (UnicodeError, ValueError, RecursionError, TypeError):
        raise ValueError("Invalid message cursor") from None
    if not isinstance(decoded, dict) or set(decoded) != _CURSOR_FIELDS:
        raise ValueError("Invalid message cursor")
    version = decoded.get("v")
    cursor_direction = decoded.get("d")
    cursor_chat = decoded.get("c")
    cursor_after = decoded.get("a")
    key = decoded.get("k")
    message_id = decoded.get("i")
    record_chat_jid = decoded.get("j")
    if (
        isinstance(version, bool)
        or not isinstance(version, int)
        or version != _CURSOR_VERSION
        or not isinstance(cursor_direction, str)
        or (cursor_chat is not None and not isinstance(cursor_chat, str))
        or (cursor_after is not None and not isinstance(cursor_after, str))
        or not isinstance(key, str)
        or not isinstance(message_id, str)
        or not isinstance(record_chat_jid, str)
    ):
        raise ValueError("Invalid message cursor")
    try:
        for value in (
            cursor_direction,
            cursor_chat,
            cursor_after,
            key,
            message_id,
            record_chat_jid,
        ):
            if value is not None:
                value.encode("utf-8")
    except UnicodeEncodeError:
        raise ValueError("Invalid message cursor") from None
    if (
        cursor_direction != direction
        or cursor_chat != chat_jid
        or cursor_after != after_key
    ):
        raise ValueError("Message cursor does not match request")
    if (
        _UTC_KEY_RE.fullmatch(key) is None
        or (cursor_after is not None and _UTC_KEY_RE.fullmatch(cursor_after) is None)
        or (cursor_chat is not None and not (1 <= len(cursor_chat) <= _MAX_ID))
        or not (1 <= len(message_id) <= _MAX_ID)
        or not (1 <= len(record_chat_jid) <= _MAX_ID)
    ):
        raise ValueError("Invalid message cursor")
    return key, message_id, record_chat_jid


def _text_value(value: object) -> str:
    if isinstance(value, str):
        return value
    if value is None:
        return ""
    if isinstance(value, (bytes, bytearray)):
        return bytes(value).decode("utf-8", "replace")
    return str(value)


def _bool_value(value: object) -> bool:
    if isinstance(value, str):
        return value.strip().lower() in {"1", "true", "t", "yes"}
    return bool(value)


def _message_record(row: tuple) -> MessageRecord | None:
    message_id = _text_value(row[0])
    chat_jid = _text_value(row[1])
    timestamp = _text_value(row[4])
    if (
        not (1 <= len(message_id) <= _MAX_ID)
        or not (1 <= len(chat_jid) <= _MAX_ID)
        or "\x00" in message_id
        or "\x00" in chat_jid
        or _UTC_KEY_RE.fullmatch(timestamp) is None
    ):
        return None
    try:
        message_id.encode("utf-8")
        chat_jid.encode("utf-8")
    except UnicodeEncodeError:
        return None
    return {
        "id": message_id,
        "chat_jid": chat_jid,
        "sender": _text_value(row[2]),
        "text": _text_value(row[3]),
        "timestamp": timestamp,
        "from_me": _bool_value(row[5]),
        "media_type": _text_value(row[6]),
    }


def _run_read(operation):
    conn = None
    try:
        conn = whatsapp.open_message_db()
        return operation(conn)
    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise whatsapp.MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            with contextlib.suppress(sqlite3.Error):
                conn.close()


def _page_query(
    direction: str,
    chat_jid: str | None,
    after_key: str | None,
    cursor_tuple: tuple[str, str, str] | None,
    limit: int,
) -> tuple[str, tuple[object, ...]]:
    operator = _PAGE_OPERATORS.get(direction)
    order = _PAGE_ORDERS.get(direction)
    if operator is None or order is None:
        raise ValueError("Invalid page direction")
    conditions: list[str] = []
    params: list[object] = []
    if chat_jid is not None:
        conditions.append("messages.chat_jid = ?")
        params.append(chat_jid)
    conditions.extend(_PAGE_VALIDITY)
    conditions.append("whatsapp_utc_key(messages.timestamp) IS NOT NULL")
    if after_key is not None:
        conditions.append("whatsapp_utc_key(messages.timestamp) > ?")
        params.append(after_key)
    if cursor_tuple is not None:
        cursor_key, cursor_id, cursor_chat = cursor_tuple
        conditions.append(
            "(whatsapp_utc_key(messages.timestamp), messages.id, "
            f"messages.chat_jid) {operator} (?, ?, ?)"
        )
        params.extend((cursor_key, cursor_id, cursor_chat))
    sql = (
        "SELECT messages.id, messages.chat_jid, messages.sender, "
        "messages.content, whatsapp_utc_key(messages.timestamp), "
        "messages.is_from_me, messages.media_type FROM messages WHERE "
        + " AND ".join(conditions)
        + f" ORDER BY whatsapp_utc_key(messages.timestamp) {order}, "
        f"messages.id {order}, messages.chat_jid {order} LIMIT ?"
    )
    params.append(limit + 1)
    return sql, tuple(params)


def _query_page(
    direction: str,
    chat_jid: str | None,
    after_key: str | None,
    cursor_tuple: tuple[str, str, str] | None,
    limit: int,
) -> list[tuple]:
    sql, params = _page_query(
        direction, chat_jid, after_key, cursor_tuple, limit
    )

    def operation(conn: sqlite3.Connection):
        return conn.execute(sql, params).fetchall()

    return _run_read(operation)


def _build_page(
    rows: list[tuple],
    *,
    limit: int,
    direction: str,
    chat_jid: str | None,
    after_key: str | None,
    input_cursor: str | None,
) -> MessagePage:
    valid_rows: list[tuple] = []
    records: list[MessageRecord] = []
    for row in rows:
        record = _message_record(row)
        if record is None:
            continue
        valid_rows.append(row)
        records.append(record)
    has_more = len(valid_rows) > limit
    emitted_rows = valid_rows[:limit]
    messages = records[:limit]
    if emitted_rows:
        last = emitted_rows[-1]
        next_cursor = _encode_cursor(
            direction=direction,
            chat_jid=chat_jid,
            after_key=after_key,
            key=_text_value(last[4]),
            message_id=_text_value(last[0]),
            record_chat_jid=_text_value(last[1]),
        )
    else:
        next_cursor = input_cursor
    return {
        "messages": messages,
        "next_cursor": next_cursor,
        "has_more": has_more,
    }


def list_messages_page(
    chat_jid: str | None = None,
    cursor: str | None = None,
    limit: int = 20,
) -> MessagePage:
    """Read one descending page of stored messages.

    Newest ``(UTC timestamp, id, chat_jid)`` tuples come first.  ``chat_jid``
    optionally restricts the read to one chat.  ``limit`` must be 1..50 and
    ``chat_jid`` when supplied must be 1..128 characters.  ``cursor`` is an
    opaque value returned by a previous descending read bound to the same chat
    filter; malformed, tampered, or mismatched cursors raise ``ValueError``.
    Rows with null/empty, overlong, or otherwise unusable ids, or with invalid
    timestamps, are omitted.  No result text is truncated here; the MCP result
    cap is enforced by the tool wrapper.
    """
    whatsapp._validate_limit(limit)
    _validate_optional_chat(chat_jid)
    decoded = None
    if cursor is not None:
        decoded = _decode_cursor(
            cursor,
            direction="desc",
            chat_jid=chat_jid,
            after_key=None,
        )
    rows = _query_page("desc", chat_jid, None, decoded, limit)
    return _build_page(
        rows,
        limit=limit,
        direction="desc",
        chat_jid=chat_jid,
        after_key=None,
        input_cursor=cursor,
    )


def get_messages_since(
    after: str,
    chat_jid: str | None = None,
    cursor: str | None = None,
    limit: int = 20,
) -> MessagePage:
    """Read one ascending page strictly after the UTC instant ``after``.

    ``after`` accepts the same ISO-8601 UTC normalization as legacy reads;
    messages with an instant equal to it are excluded.  Results are ordered by
    ``(UTC timestamp, id, chat_jid)`` ascending.  A cursor is bound to this
    ascending direction, the chat filter, and the normalized ``after`` value,
    so an equivalent timezone spelling is accepted while another instant,
    direction, or chat filter raises ``ValueError``.  ``limit`` is 1..50.
    Rows with null/empty, overlong, or otherwise unusable ids, or with invalid
    timestamps, are omitted.  No cross-call synchronization is provided; late
    inserts after the cursor can appear on a later poll and earlier inserts
    are not backfilled.  The cursor is returned even on the final page so it
    can serve as an incremental checkpoint.
    """
    whatsapp._validate_limit(limit)
    _validate_optional_chat(chat_jid)
    after_key = whatsapp._parse_date_bound(after, "after")
    decoded = None
    if cursor is not None:
        decoded = _decode_cursor(
            cursor,
            direction="asc",
            chat_jid=chat_jid,
            after_key=after_key,
        )
    rows = _query_page("asc", chat_jid, after_key, decoded, limit)
    return _build_page(
        rows,
        limit=limit,
        direction="asc",
        chat_jid=chat_jid,
        after_key=after_key,
        input_cursor=cursor,
    )


def get_message_by_id(chat_jid: str, message_id: str) -> MessageRecord | None:
    """Look up one message by the exact ``(chat_jid, message_id)`` pair.

    Both identifiers must be 1..128 characters.  Returns ``None`` when the
    pair is absent or its stored timestamp is invalid; null/empty or overlong
    stored identifiers are omitted rather than matched.  Query strings are
    bound parameters.
    """
    _validate_identifier("chat_jid", chat_jid)
    _validate_identifier("message_id", message_id)

    def operation(conn: sqlite3.Connection):
        return conn.execute(
            "SELECT messages.id, messages.chat_jid, messages.sender, "
            "messages.content, whatsapp_utc_key(messages.timestamp), "
            "messages.is_from_me, messages.media_type FROM messages "
            "WHERE typeof(messages.id) = 'text' "
            "AND length(messages.id) BETWEEN 1 AND 128 "
            "AND typeof(messages.chat_jid) = 'text' "
            "AND length(messages.chat_jid) BETWEEN 1 AND 128 "
            "AND instr(messages.id, char(0)) = 0 "
            "AND instr(messages.chat_jid, char(0)) = 0 "
            "AND messages.chat_jid = ? AND messages.id = ? "
            "AND whatsapp_utc_key(messages.timestamp) IS NOT NULL LIMIT 1",
            (chat_jid, message_id),
        ).fetchone()

    row = _run_read(operation)
    if row is None:
        return None
    return _message_record(row)
