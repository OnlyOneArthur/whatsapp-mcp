import asyncio
import json
import logging
import os
import shutil
import sqlite3
import sys
from contextlib import closing, redirect_stdout
from io import StringIO
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

import requests
from mcp import ClientSession, StdioServerParameters
from mcp.client.stdio import stdio_client

from whatsapp import send_message


def check_read_only_store(root: Path) -> None:
    import whatsapp

    data = root / "custom # %"
    data.mkdir()
    db_path = data / "messages.db"
    with (
        patch.object(whatsapp, "MESSAGES_DB_PATH", str(root / "unused-legacy.db")),
        patch.dict(os.environ, {"WHATSAPP_MCP_DATA_DIR": str(data)}),
    ):
        stdout, stderr = StringIO(), StringIO()
        with (
            redirect_stdout(stdout),
            patch.object(whatsapp.logger, "handlers", [logging.StreamHandler(stderr)]),
            patch.object(whatsapp.logger, "propagate", False),
        ):
            try:
                whatsapp.list_messages(include_context=False)
            except whatsapp.MessageStoreError as exc:
                assert str(exc) == "Message database read failed"
            else:
                raise AssertionError("Store failure looked like an empty result")
        assert not stdout.getvalue()
        assert stderr.getvalue().strip() == "Message database read failed"
        assert not db_path.exists() and not (root / "unused-legacy.db").exists(), (
            "A failed read must never create a DB"
        )
        with closing(sqlite3.connect(db_path)) as db, db:
            db.execute("CREATE TABLE fixture (value TEXT)")
        with closing(whatsapp.open_message_db()) as db:
            assert db.execute("SELECT count(*) FROM fixture").fetchone() == (0,)
            try:
                db.execute("INSERT INTO fixture VALUES ('unexpected write')")
            except sqlite3.OperationalError as exc:
                assert "readonly" in str(exc), exc
            else:
                raise AssertionError("Message store accepted a write")


def create_fixture(root: Path) -> Path:
    # Mirror the legacy layout so the subprocess cannot open the operator's DB.
    app = root / "whatsapp-mcp-server"
    app.mkdir()
    for name in ("main.py", "whatsapp.py", "audio.py"):
        shutil.copyfile(Path(__file__).with_name(name), app / name)

    store = root / "whatsapp-bridge" / "store"
    store.mkdir(parents=True)
    with closing(sqlite3.connect(store / "messages.db")) as db, db:
        db.executescript("""
            CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
            CREATE TABLE messages (
                id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
                is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT, media_key BLOB,
                file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
                PRIMARY KEY (id, chat_jid), FOREIGN KEY (chat_jid) REFERENCES chats(jid)
            );
            INSERT INTO chats VALUES ('100@g.us', 'Fixture chat', '2025-01-02 03:04:05');
            INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
            VALUES ('fixture-other', '100@g.us', '200', 'Unrelated text', '2025-01-02 03:04:06', 1),
                   ('fixture-message', '100@g.us', '200', 'Synthetic text', '2025-01-02 03:04:05', 1);
        """)
    return app


async def check_stdio(app: Path) -> None:
    server = StdioServerParameters(
        command=sys.executable,
        args=["-c", (
            "import runpy; from unittest.mock import patch; "
            "patch('requests.sessions.Session.request', side_effect=AssertionError('bridge I/O')).start(); "
            "runpy.run_path('main.py', run_name='__main__')"
        )],
        cwd=app,
        env={
            "WHATSAPP_MCP_BRIDGE_TOKEN": "",
            "WHATSAPP_MCP_ENABLE_TEXT_SEND": "",
            "WHATSAPP_MCP_ALLOWED_RECIPIENTS": "",
            "WHATSAPP_MCP_DATA_DIR": "",
        },
    )
    async with (
        asyncio.timeout(20),
        stdio_client(server) as (read, write),
        ClientSession(read, write) as session,
    ):
        initialized = await session.initialize()
        assert initialized.protocolVersion == "2025-11-25", initialized.protocolVersion
        assert initialized.capabilities.tools is not None
        tools = (await session.list_tools()).tools
        assert {tool.name for tool in tools} == {
            "search_contacts", "list_messages", "list_chats", "get_chat", "get_direct_chat_by_contact",
            "get_contact_chats", "get_last_interaction", "get_message_context", "send_message",
            "send_file", "send_audio_message", "download_media",
        }
        assert all(getattr(tool, "outputSchema", None) is None for tool in tools)
        chat = await session.call_tool("get_chat", {"chat_jid": "100@g.us"})
        assert not chat.isError and len(chat.content) == 1, chat.content
        assert getattr(chat, "structuredContent", None) is None
        chat_block = chat.content[0]
        assert chat_block.type == "text"
        assert json.loads(chat_block.text) == {
            "jid": "100@g.us", "name": "Fixture chat", "last_message_time": "2025-01-02T03:04:06",
            "last_message": "Unrelated text", "last_sender": "200", "last_is_from_me": 1,
        }
        missing_chat = await session.call_tool("get_chat", {"chat_jid": "missing@g.us"})
        assert not missing_chat.isError and missing_chat.content == [], missing_chat.content
        context = await session.call_tool(
            "get_message_context",
            {"message_id": "fixture-message", "chat_jid": "100@g.us", "before": 0, "after": 0},
        )
        assert not context.isError and len(context.content) == 1, context.content
        context_block = context.content[0]
        assert context_block.type == "text"
        context_text = context_block.text
        assert "Synthetic text" in context_text, context_text
        assert "Unrelated text" not in context_text, context_text
        result = await session.call_tool(
            "list_messages",
            {"query": "Synthetic", "chat_jid": "100@g.us", "include_context": False},
        )
        expected = "[2025-01-02 03:04:05] Chat: Fixture chat From: Me: Synthetic text\n"
        assert not result.isError, result.content
        assert len(result.content) == 1, result.content
        block = result.content[0]
        assert block.type == "text" and block.text == expected, result.content
        for name, arguments in (
            ("list_messages", {"limit": -1}),
            ("list_chats", {"page": 1001}),
            ("get_contact_chats", {"jid": "100@g.us", "limit": 51}),
            ("get_message_context", {"message_id": "fixture-message", "before": 6}),
            ("list_messages", {"query": "x" * 513}),
        ):
            invalid = await session.call_tool(name, arguments)
            assert invalid.isError, (name, invalid.content)
        for name, arguments, message in (
            ("send_message", {"recipient": "100@g.us", "message": "Fixture"}, "Text sending is disabled"),
            ("send_file", {"recipient": "100@g.us", "media_path": "fixture.png"}, "Media is disabled"),
            ("send_audio_message", {"recipient": "100@g.us", "media_path": "fixture.wav"}, "Media is disabled"),
            ("download_media", {"message_id": "fixture-message", "chat_jid": "100@g.us"}, "Media is disabled"),
        ):
            denied = await session.call_tool(name, arguments)
            assert not denied.isError and len(denied.content) == 1, denied.content
            denied_block = denied.content[0]
            assert denied_block.type == "text", denied.content
            assert json.loads(denied_block.text) == {"success": False, "message": message}, denied.content
        empty = await session.call_tool("list_messages", {"query": "no matching fixture"})
        assert not empty.isError and empty.content[0].type == "text"
        assert empty.content[0].text == "No messages to display."
        db_path = app.parent / "whatsapp-bridge" / "store" / "messages.db"
        with closing(sqlite3.connect(db_path)) as db, db:
            db.execute("UPDATE messages SET content = ? WHERE id = 'fixture-message'", ("👍" * 20000,))
        oversized = await session.call_tool("list_messages", {"include_context": False})
        assert oversized.isError and oversized.content[0].type == "text"
        assert "Result exceeds" in oversized.content[0].text
        db_path.rename(db_path.with_suffix(".offline"))
        unavailable = await session.call_tool("list_messages", {})
        assert unavailable.isError and unavailable.content[0].type == "text"
        assert "Message database read failed" in unavailable.content[0].text
        assert not db_path.exists()
        print(f"MCP initialized; {len(tools)} tools listed; retrieval, budget and side-effect checks passed")


def check_text_send_policy() -> None:
    fixture_token = "0123456789abcdef" * 4
    env = {
        "WHATSAPP_MCP_BRIDGE_TOKEN": fixture_token,
        "WHATSAPP_MCP_ENABLE_TEXT_SEND": "1",
        "WHATSAPP_MCP_ALLOWED_RECIPIENTS": " 100@g.us , 100 ",
    }
    with patch.dict(os.environ, env), patch("requests.Session", autospec=True) as session:
        assert send_message("100", "Fixture") == (False, "Recipient is not allowed")
        assert send_message("200@g.us", "Fixture") == (False, "Recipient is not allowed")
        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": ""}):
            assert send_message("100@g.us", "Fixture") == (False, "Bridge credential is not configured")
        session.assert_not_called()
        client = session.return_value.__enter__.return_value
        client.post.return_value.status_code = 200
        client.post.return_value.json.return_value = {"success": True}
        assert send_message("100@g.us", "Fixture") == (True, "Message sent")
        assert client.trust_env is False
        client.post.assert_called_once_with(
            "http://127.0.0.1:8080/api/send",
            json={"recipient": "100@g.us", "message": "Fixture"},
            headers={"Authorization": f"Bearer {fixture_token}"},
            allow_redirects=False,
            timeout=(3, 25),
        )
        client.post.side_effect = requests.Timeout("fixture")
        assert send_message("100@g.us", "Fixture") == (False, "Bridge request failed; delivery may be unknown")
        assert client.post.call_count == 2  # No retry after an ambiguous result.
        client.post.side_effect = None
        client.post.return_value.status_code = 502
        assert send_message("100@g.us", "Fixture") == (False, "Bridge failed to confirm delivery (HTTP 502); delivery may be unknown")
        assert client.post.call_count == 3


async def main() -> None:
    check_text_send_policy()
    with TemporaryDirectory(prefix="whatsapp-mcp-smoke-") as directory:
        await check_stdio(create_fixture(Path(directory)))
        check_read_only_store(Path(directory))


if __name__ == "__main__":
    asyncio.run(main())
