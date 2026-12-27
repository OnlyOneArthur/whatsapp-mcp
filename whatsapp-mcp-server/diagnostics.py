import contextlib
import json
import logging
import os
import re
import sqlite3
from typing import Literal, TypedDict

import requests

if __package__:
    from . import whatsapp
else:
    import whatsapp


class ConnectionStatus(TypedDict):
    reachable: bool
    ready: bool


class Capabilities(TypedDict):
    enabled: list[str]


class ActionStatus(TypedDict):
    status: str


class UnreadChat(TypedDict):
    chat_jid: str
    unread_count: int | None
    marked_unread: bool | None
    conversation_ts: int
    observed_at: int


class UnreadChats(TypedDict):
    available: bool
    source: Literal["history_sync"]
    chats: list[UnreadChat]


logger = logging.getLogger(__name__)
_UNREAD_TABLE = "chat_read_state_v1"
_MAX_CHAT_JID = 128
_MAX_UNREAD_COUNT = 2**31 - 1
_MAX_UNIX_SECONDS = 2**63 - 1
_ENABLE_PREFIX = "WHATSAPP_MCP_ENABLE_"
_APPROVAL_ID_RE = re.compile(r"^apr_[0-9a-f]{16}$")
_TOKEN_RE = re.compile(r"^[0-9a-fA-F]{64}$")
_ACTION_STATUSES = frozenset(
    {
        "pending_approval",
        "in_progress",
        "approved",
        "denied",
        "expired",
        "failed",
        "unknown_delivery",
        "not_found",
    }
)
_REQUEST_TIMEOUT = (2, 2)
_MAX_RESPONSE_BYTES = 1024


def _readyz_url() -> str:
    base = whatsapp.WHATSAPP_API_BASE_URL.rstrip("/")
    if base.endswith("/api"):
        base = base[: -len("/api")]
    return f"{base}/readyz"


def _action_status_url() -> str:
    return f"{whatsapp.WHATSAPP_API_BASE_URL.rstrip('/')}/action-status"


def _pairs_without_duplicates(pairs: list[tuple[str, object]]) -> dict[str, object]:
    result: dict[str, object] = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate key")
        result[key] = value
    return result


def _read_json_bounded(response: requests.Response) -> object | None:
    chunks: list[bytes] = []
    total = 0
    try:
        for chunk in response.iter_content(chunk_size=_MAX_RESPONSE_BYTES):
            if not isinstance(chunk, (bytes, bytearray)):
                return None
            total += len(chunk)
            if total > _MAX_RESPONSE_BYTES:
                return None
            chunks.append(bytes(chunk))
    except (requests.RequestException, AttributeError, TypeError, ValueError):
        return None
    try:
        return json.loads(
            b"".join(chunks).decode("utf-8"),
            object_pairs_hook=_pairs_without_duplicates,
        )
    except (UnicodeDecodeError, ValueError):
        return None


def get_connection_status() -> ConnectionStatus:
    """Report loopback bridge reachability and current readiness."""
    try:
        with requests.Session() as session:
            session.trust_env = False
            with session.get(
                _readyz_url(),
                allow_redirects=False,
                timeout=_REQUEST_TIMEOUT,
                stream=True,
            ) as response:
                return {
                    "reachable": True,
                    "ready": response.status_code == 204,
                }
    except (requests.RequestException, ValueError):
        return {"reachable": False, "ready": False}


def get_capabilities() -> Capabilities:
    """List locally enabled capability flags without contacting the bridge."""
    policy = whatsapp._load_runtime_policy()
    source = os.environ if policy is None else policy
    enabled = sorted(
        {
            key[len(_ENABLE_PREFIX) :].lower()
            for key, value in source.items()
            if key.startswith(_ENABLE_PREFIX)
            and len(key) > len(_ENABLE_PREFIX)
            and value == "1"
        }
    )
    return {"enabled": enabled}


def _valid_unread_chat_jid(value: object) -> bool:
    return (
        isinstance(value, str)
        and 1 <= len(value) <= _MAX_CHAT_JID
        and all(ord(char) >= 32 and ord(char) != 127 for char in value)
    )


def _valid_int(value: object, minimum: int, maximum: int) -> bool:
    return type(value) is int and minimum <= value <= maximum


def _valid_unread_row(row: object) -> UnreadChat | None:
    if not isinstance(row, tuple) or len(row) != 5:
        return None
    chat_jid, unread_count, marked_unread, conversation_ts, observed_at = row
    if not _valid_unread_chat_jid(chat_jid):
        return None
    if unread_count is not None and not _valid_int(
        unread_count, 0, _MAX_UNREAD_COUNT
    ):
        return None
    if marked_unread is not None and not _valid_int(marked_unread, 0, 1):
        return None
    if unread_count is None and marked_unread is None:
        return None
    if not _valid_int(conversation_ts, 1, _MAX_UNIX_SECONDS):
        return None
    if not _valid_int(observed_at, 1, _MAX_UNIX_SECONDS):
        return None
    return {
        "chat_jid": chat_jid,
        "unread_count": unread_count,
        "marked_unread": None if marked_unread is None else bool(marked_unread),
        "conversation_ts": conversation_ts,
        "observed_at": observed_at,
    }


def list_unread_chats(limit: int = 20) -> UnreadChats:
    """Return usable history-sync unread snapshots without bridge I/O."""
    whatsapp._validate_limit(limit)
    unavailable: UnreadChats = {
        "available": False,
        "source": "history_sync",
        "chats": [],
    }
    conn = None
    try:
        conn = whatsapp.open_message_db()
        table = conn.execute(
            "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?",
            (_UNREAD_TABLE,),
        ).fetchone()
        if table is None:
            return unavailable
        rows = conn.execute(
            "SELECT chat_jid, unread_count, marked_unread, conversation_ts, observed_at "
            "FROM chat_read_state_v1 WHERE "
            "typeof(chat_jid) = 'text' "
            "AND length(chat_jid) BETWEEN 1 AND ? "
            "AND instr(chat_jid, char(0)) = 0 "
            "AND (unread_count IS NULL OR (typeof(unread_count) = 'integer' "
            "AND unread_count BETWEEN 0 AND ?)) "
            "AND (marked_unread IS NULL OR (typeof(marked_unread) = 'integer' "
            "AND marked_unread IN (0, 1))) "
            "AND typeof(conversation_ts) = 'integer' "
            "AND conversation_ts BETWEEN 1 AND ? "
            "AND typeof(observed_at) = 'integer' "
            "AND observed_at BETWEEN 1 AND ? "
            "AND (unread_count IS NOT NULL OR marked_unread IS NOT NULL) "
            "ORDER BY CASE WHEN unread_count > 0 OR marked_unread = 1 "
            "THEN 0 ELSE 1 END, conversation_ts DESC, chat_jid ASC",
            (
                _MAX_CHAT_JID,
                _MAX_UNREAD_COUNT,
                _MAX_UNIX_SECONDS,
                _MAX_UNIX_SECONDS,
            ),
        )
        chats: list[UnreadChat] = []
        available = False
        for row in rows:
            record = _valid_unread_row(row)
            if record is None:
                continue
            available = True
            listed = (
                record["unread_count"] is not None
                and record["unread_count"] > 0
            ) or record["marked_unread"] is True
            if not listed:
                break
            if len(chats) < limit:
                chats.append(record)
            if len(chats) >= limit:
                break
        return {
            "available": available,
            "source": "history_sync",
            "chats": chats,
        }
    except sqlite3.Error:
        logger.warning("Message database read failed")
        raise whatsapp.MessageStoreError("Message database read failed") from None
    finally:
        if conn is not None:
            with contextlib.suppress(sqlite3.Error):
                conn.close()


def get_action_status(approval_id: str) -> ActionStatus:
    """Look up one approval status without approving, denying or replaying it."""
    if not isinstance(approval_id, str) or not _APPROVAL_ID_RE.fullmatch(approval_id):
        return {"status": "unavailable"}
    policy = whatsapp._load_runtime_policy()
    token = whatsapp._policy_get(policy, "WHATSAPP_MCP_BRIDGE_TOKEN")
    if not isinstance(token, str) or not _TOKEN_RE.fullmatch(token):
        return {"status": "unavailable"}
    payload: object | None = None
    try:
        with requests.Session() as session:
            session.trust_env = False
            with session.get(
                _action_status_url(),
                params={"id": approval_id},
                headers={"Authorization": f"Bearer {token}"},
                allow_redirects=False,
                timeout=_REQUEST_TIMEOUT,
                stream=True,
            ) as response:
                if response.status_code != 200:
                    return {"status": "unavailable"}
                payload = _read_json_bounded(response)
    except (requests.RequestException, ValueError):
        return {"status": "unavailable"}
    if not isinstance(payload, dict) or set(payload) != {"status"}:
        return {"status": "unavailable"}
    status = payload.get("status")
    if not isinstance(status, str) or status not in _ACTION_STATUSES:
        return {"status": "unavailable"}
    return {"status": status}
