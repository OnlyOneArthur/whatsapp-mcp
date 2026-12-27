"""R22 contract tests for the opt-in local FTS5 index and MCP surfaces.

Every test uses a temporary synthetic store.  No live WhatsApp session, bridge,
network request, or operator database is touched.
"""

import asyncio
import os
import sqlite3
import stat
import subprocess
import sys
import unittest
from contextlib import closing, contextmanager
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import Any

from mcp import ClientSession, StdioServerParameters
from mcp.client.stdio import stdio_client
from mcp.types import TextContent, TextResourceContents
from pydantic import AnyUrl

import fts_index
import main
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


@contextmanager
def environment(**values: str | None):
    old = os.environ.copy()
    try:
        for key, value in values.items():
            if value is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = value
        yield
    finally:
        os.environ.clear()
        os.environ.update(old)


class FTSStoreTestCase(unittest.TestCase):
    def setUp(self):
        self._tmp = TemporaryDirectory()
        self.root = Path(self._tmp.name)
        self.data_dir = self.root / "data"
        self.data_dir.mkdir()
        self.db_path = self.data_dir / "messages.db"
        self.fts_path = self.root / "fts" / "index.db"
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.executescript(SCHEMA)

    def tearDown(self):
        self._tmp.cleanup()

    def env(self, fts_path: Path | str | None | bool = True):
        if fts_path is True:
            fts_path = self.fts_path
        values: dict[str, str | None] = {"WHATSAPP_MCP_DATA_DIR": str(self.data_dir)}
        values["WHATSAPP_MCP_FTS_DB_PATH"] = None if fts_path is None else str(fts_path)
        return environment(**values)

    def chat(self, jid: str, name: str, last_message_time: str):
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute(
                "INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
                (jid, name, last_message_time),
            )

    def message(
        self,
        message_id: str,
        chat_jid: str,
        sender: str,
        content: str,
        timestamp: str,
        is_from_me: int = 0,
        media_type: str | None = None,
    ):
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute(
                "INSERT INTO messages "
                "(id, chat_jid, sender, content, timestamp, is_from_me, media_type) "
                "VALUES (?, ?, ?, ?, ?, ?, ?)",
                (
                    message_id,
                    chat_jid,
                    sender,
                    content,
                    timestamp,
                    is_from_me,
                    media_type,
                ),
            )

    def update(self, message_id: str, chat_jid: str, content: str):
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute(
                "UPDATE messages SET content = ? WHERE id = ? AND chat_jid = ?",
                (content, message_id, chat_jid),
            )

    def delete(self, message_id: str, chat_jid: str):
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute(
                "DELETE FROM messages WHERE id = ? AND chat_jid = ?",
                (message_id, chat_jid),
            )

    def search(self, query: str, **kwargs: Any) -> str:
        with self.env():
            return fts_index.search_messages_fts(query, **kwargs)


class FailClosedTests(FTSStoreTestCase):
    def test_unset_path_is_disabled_without_creating_files(self):
        self.chat("100@g.us", "Fixture", "2025-01-02 03:04:05")
        self.message("m1", "100@g.us", "200", "alpha", "2025-01-02 03:04:05")
        before = set(self.root.rglob("*"))
        with (
            self.env(None),
            self.assertRaisesRegex(fts_index.FTSIndexError, "disabled"),
        ):
            fts_index.search_messages_fts("alpha")
        self.assertEqual(before, set(self.root.rglob("*")))

    def test_relative_path_and_missing_source_fail_closed(self):
        with (
            self.env("relative/index.db"),
            self.assertRaisesRegex(fts_index.FTSIndexError, "absolute"),
        ):
            fts_index.search_messages_fts("alpha")
        self.assertFalse((self.root / "fts").exists())

        self.db_path.rename(self.db_path.with_suffix(".offline"))
        with self.env(), self.assertRaisesRegex(fts_index.FTSIndexError, "unavailable"):
            fts_index.search_messages_fts("alpha")
        self.assertFalse(self.fts_path.exists())


class PathSafetyTests(FTSStoreTestCase):
    def test_source_alias_symlink_and_hardlink_are_rejected(self):
        self.chat("100@g.us", "Fixture", "2025-01-02 03:04:05")
        self.message("m1", "100@g.us", "200", "alpha", "2025-01-02 03:04:05")
        for alias in (self.db_path, self.data_dir / "whatsapp.db"):
            alias.parent.mkdir(parents=True, exist_ok=True)
            if alias != self.db_path and not alias.exists():
                alias.touch()
            with (
                self.subTest(alias=alias),
                self.env(alias),
                self.assertRaises(fts_index.FTSIndexError),
            ):
                fts_index.search_messages_fts("alpha")

        link = self.root / "source-link.db"
        link.symlink_to(self.db_path)
        with self.env(link), self.assertRaisesRegex(fts_index.FTSIndexError, "symlink"):
            fts_index.search_messages_fts("alpha")

        hardlink = self.root / "source-hardlink.db"
        os.link(self.db_path, hardlink)
        with (
            self.env(hardlink),
            self.assertRaisesRegex(fts_index.FTSIndexError, "alias"),
        ):
            fts_index.search_messages_fts("alpha")

        parent_link = self.root / "linked-parent"
        parent_link.symlink_to(self.data_dir, target_is_directory=True)
        with (
            self.env(parent_link / "index.db"),
            self.assertRaisesRegex(fts_index.FTSIndexError, "symlink"),
        ):
            fts_index.search_messages_fts("alpha")

    def test_private_permissions_and_delete_journal(self):
        self.chat("100@g.us", "Fixture", "2025-01-02 03:04:05")
        self.message("m1", "100@g.us", "200", "alpha", "2025-01-02 03:04:05")
        source_mode = stat.S_IMODE(self.db_path.stat().st_mode)
        self.search("alpha")
        self.assertEqual(stat.S_IMODE(self.fts_path.parent.stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE(self.fts_path.stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(self.db_path.stat().st_mode), source_mode)
        self.assertFalse(Path(str(self.fts_path) + "-wal").exists())
        self.assertFalse(Path(str(self.fts_path) + "-shm").exists())
        with closing(sqlite3.connect(self.fts_path)) as db:
            self.assertEqual(db.execute("PRAGMA journal_mode").fetchone(), ("delete",))

    def test_source_and_session_sidecars_are_rejected(self):
        self.chat("100@g.us", "Fixture", "2025-01-02 03:04:05")
        self.message("m1", "100@g.us", "200", "alpha", "2025-01-02 03:04:05")
        bases = (self.db_path, self.data_dir / "whatsapp.db")
        for base in bases:
            if not base.exists():
                base.touch()
            for suffix in ("-wal", "-shm", "-journal"):
                alias = Path(str(base) + suffix)
                alias.write_text("sidecar sentinel")
                before = alias.read_bytes()
                with self.subTest(alias=alias):
                    for action in (
                        fts_index.sync_fts_index,
                        lambda: fts_index.search_messages_fts("alpha"),
                        lambda alias=alias: fts_index.purge_fts_index(alias),
                    ):
                        with (
                            self.env(alias),
                            self.assertRaisesRegex(fts_index.FTSIndexError, "alias"),
                        ):
                            action()
                        self.assertEqual(alias.read_bytes(), before)
                        self.assertFalse(self.fts_path.exists())

    def test_private_file_rejects_symlink_without_changing_target_mode(self):
        target = self.root / "private-target"
        target.write_text("keep this", encoding="utf-8")
        target.chmod(0o644)
        link = self.root / "private-link"
        link.symlink_to(target)
        with self.assertRaisesRegex(fts_index.FTSIndexError, "regular|symlink"):
            fts_index._ensure_private_file(link)
        self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o644)
        self.assertEqual(target.read_text(encoding="utf-8"), "keep this")
        created = self.root / "private-created"
        fts_index._ensure_private_file(created)
        self.assertEqual(stat.S_IMODE(created.stat().st_mode), 0o600)


class SyncAndSearchTests(FTSStoreTestCase):
    def setUp(self):
        super().setUp()
        self.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:06")
        self.chat("200@s.whatsapp.net", "Direct chat", "2025-01-01 00:00:00")
        self.message("m1", "100@g.us", "200", "alpha beta", "2025-01-02 03:04:05", 1)
        self.message("m2", "100@g.us", "200", "gamma alpha", "2025-01-02 03:04:04", 0)
        self.message(
            "m3", "200@s.whatsapp.net", "200", "alpha direct", "2025-01-01 00:00:00", 0
        )
        self.message("m4", "100@g.us", "200", "beta only", "2025-01-02 03:04:03", 0)

    def test_format_order_filters_and_pagination(self):
        before = self.db_path.read_bytes()
        text = self.search("alpha")
        self.assertIn(
            "[2025-01-02 03:04:05Z] [id: m1] Chat: Fixture chat From: Me: alpha beta",
            text,
        )
        self.assertIn("[id: m2] Chat: Fixture chat From: 200: gamma alpha", text)
        self.assertLess(text.index("[id: m1]"), text.index("[id: m2]"))
        self.assertEqual(self.db_path.read_bytes(), before)

        self.assertNotIn("m3", self.search("alpha", chat_jid="100@g.us"))
        self.assertIn("m3", self.search("alpha", chat_jid="200@s.whatsapp.net"))
        after_text = self.search("alpha", after="2025-01-02T03:04:04Z")
        self.assertIn("m1", after_text)
        self.assertNotIn("m2", after_text)
        before_text = self.search("alpha", before="2025-01-02T03:04:05Z")
        self.assertIn("m2", before_text)
        self.assertNotIn("m1", before_text)

        page0 = self.search("alpha", limit=1, page=0)
        page1 = self.search("alpha", limit=1, page=1)
        self.assertIn("m1", page0)
        self.assertIn("m2", page1)
        self.assertNotEqual(page0, page1)

    def test_edit_revoke_insert_and_source_delete_are_reconciled(self):
        self.assertIn("alpha beta", self.search("alpha"))
        self.update("m1", "100@g.us", "edited visible")
        self.assertIn("edited visible", self.search("visible"))
        self.assertNotIn("m1", self.search("alpha"))

        self.update("m1", "100@g.us", "[Message deleted]")
        self.assertIn("[Message deleted]", self.search("deleted"))
        self.assertNotIn("edited visible", self.search("visible"))

        self.message(
            "m5", "100@g.us", "200", "inserted needle", "2025-01-02 03:04:07", 0
        )
        self.assertIn("m5", self.search("needle"))

        self.delete("m5", "100@g.us")
        self.assertNotIn("m5", self.search("needle"))
        with self.env():
            self.assertEqual(fts_index.sync_fts_index(), 4)

    def test_sync_false_refuses_changed_source_and_missing_metadata(self):
        self.assertIn("alpha beta", self.search("alpha"))
        self.update("m1", "100@g.us", "stale replacement text")
        with self.env(), self.assertRaisesRegex(
            fts_index.FTSIndexError, "stale; run sync"
        ):
            fts_index.search_messages_fts("stale", sync=False)
        self.assertIn("stale replacement", self.search("stale"))
        with self.env(), closing(sqlite3.connect(self.fts_path)) as db, db:
            db.execute("DELETE FROM fts_meta WHERE key LIKE 'source_%'")
        with self.env(), self.assertRaisesRegex(
            fts_index.FTSIndexError, "stale; run sync"
        ):
            fts_index.search_messages_fts("stale", sync=False)

    def test_busy_timeout_is_five_seconds_on_both_connections(self):
        self.search("alpha")
        with self.env(), closing(whatsapp.open_message_db()) as db:
            self.assertEqual(db.execute("PRAGMA busy_timeout").fetchone(), (5000,))
        with self.env():
            for writable in (False, True):
                with self.subTest(writable=writable), closing(
                    fts_index._connect(self.fts_path, writable=writable)
                ) as db:
                    self.assertEqual(
                        db.execute("PRAGMA busy_timeout").fetchone(), (5000,)
                    )

    def test_sync_false_detects_same_size_same_mtime_update(self):
        self.assertIn("alpha beta", self.search("alpha"))
        before = self.db_path.stat()
        self.update("m1", "100@g.us", "ALPHA BETA")
        os.utime(self.db_path, ns=(before.st_atime_ns, before.st_mtime_ns))
        after = self.db_path.stat()
        self.assertEqual(after.st_size, before.st_size)
        self.assertEqual(after.st_mtime_ns, before.st_mtime_ns)
        with (
            self.env(),
            self.assertRaisesRegex(fts_index.FTSIndexError, "stale"),
        ):
            fts_index.search_messages_fts("alpha", sync=False)

    def test_query_builder_is_literal_and_bounded(self):
        self.assertEqual(self.search("nothing-here"), "No messages to display.")
        for query in (
            'alpha" OR "beta',
            "NEAR(alpha beta)",
            "chat_jid:secret",
            "alpha OR beta",
        ):
            with self.subTest(query=query):
                text = self.search(query)
                self.assertNotIn("m4", text)
        for query in (
            "",
            "   ",
            "*",
            "***",
            "alpha\x00beta",
            "x" * 513,
            " ".join(["term"] * 33),
        ):
            with self.subTest(query=query), self.assertRaises(ValueError):
                self.search(query)

    def test_character_budget_is_enforced(self):
        self.message(
            "large", "100@g.us", "200", "alpha " + "x" * 200, "2025-01-02 03:04:08", 0
        )
        text = self.search("alpha", limit=1, page=0, max_chars=40)
        self.assertLessEqual(len(text), 40)
        self.assertIn("[id: large]", text)


class PurgeTests(FTSStoreTestCase):
    def test_purge_removes_only_derived_files(self):
        self.chat("100@g.us", "Fixture", "2025-01-02 03:04:05")
        self.message("m1", "100@g.us", "200", "alpha", "2025-01-02 03:04:05")
        with self.env():
            self.search("alpha")
            self.assertTrue(self.fts_path.exists())
            Path(str(self.fts_path) + "-wal").touch()
            Path(str(self.fts_path) + "-shm").touch()
            before = self.db_path.read_bytes()
            fts_index.purge_fts_index(self.fts_path)
        self.assertFalse(self.fts_path.exists())
        for suffix in ("-wal", "-shm", "-journal"):
            self.assertFalse(Path(str(self.fts_path) + suffix).exists())
        self.assertEqual(self.db_path.read_bytes(), before)

    def test_purge_refuses_source_alias(self):
        with self.env(), self.assertRaisesRegex(fts_index.FTSIndexError, "alias"):
            fts_index.purge_fts_index(self.db_path)
        self.assertTrue(self.db_path.exists())

    def test_cli_purge(self):
        self.chat("100@g.us", "Fixture", "2025-01-02 03:04:05")
        self.message("m1", "100@g.us", "200", "alpha", "2025-01-02 03:04:05")
        with self.env():
            fts_index.search_messages_fts("alpha")
            result = subprocess.run(
                [sys.executable, "-m", "fts_index", "--purge"],
                cwd=Path(__file__).parent,
                env=os.environ.copy(),
                capture_output=True,
                text=True,
                timeout=10,
                check=False,
            )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(self.fts_path.exists())
        with closing(sqlite3.connect(self.db_path)) as db:
            self.assertEqual(
                db.execute("SELECT count(*) FROM messages").fetchone(), (1,)
            )


class MCPResourcePromptAndToolTests(FTSStoreTestCase):
    def setUp(self):
        super().setUp()
        self.chat("100@g.us", "Fixture chat", "2025-01-02 03:04:05")
        self.message(
            "m1", "100@g.us", "200", "alpha fixture text", "2025-01-02 03:04:05", 0
        )
        self.message(
            "m2", "100@g.us", "200", "second fixture text", "2025-01-02 03:04:04", 1
        )

    async def _exercise(self):
        server = StdioServerParameters(
            command=sys.executable,
            args=["main.py"],
            cwd=Path(__file__).parent,
            env={
                "WHATSAPP_MCP_DATA_DIR": str(self.data_dir),
                "WHATSAPP_MCP_FTS_DB_PATH": str(self.fts_path),
            },
        )
        async with (
            asyncio.timeout(20),
            stdio_client(server) as (read, write),
            ClientSession(read, write) as session,
        ):
            await session.initialize()
            tools = {tool.name: tool for tool in (await session.list_tools()).tools}
            self.assertEqual(len(tools), 26)
            self.assertLessEqual(
                {
                    "get_action_status",
                    "get_capabilities",
                    "get_connection_status",
                    "get_message_by_id",
                    "get_messages_since",
                    "list_messages_page",
                    "list_unread_chats",
                },
                tools.keys(),
            )
            unread_tool = tools["list_unread_chats"]
            assert unread_tool.annotations is not None
            self.assertTrue(unread_tool.annotations.readOnlyHint)
            self.assertFalse(unread_tool.annotations.openWorldHint)
            unread = await session.call_tool("list_unread_chats", {})
            self.assertFalse(unread.isError, unread.content)
            self.assertEqual(
                unread.structuredContent,
                {"available": False, "source": "history_sync", "chats": []},
            )
            tool = tools["search_messages_fts"]
            assert tool.annotations is not None
            self.assertTrue(tool.annotations.readOnlyHint)
            self.assertFalse(tool.annotations.openWorldHint)
            result = await session.call_tool("search_messages_fts", {"query": "alpha"})
            self.assertFalse(result.isError, result.content)
            assert result.structuredContent is not None
            self.assertIn("alpha fixture text", result.structuredContent["result"])

            resources = {
                str(resource.uri)
                for resource in (await session.list_resources()).resources
            }
            self.assertIn("whatsapp://chats/recent", resources)
            templates = {
                template.uriTemplate
                for template in (
                    await session.list_resource_templates()
                ).resourceTemplates
            }
            self.assertIn("whatsapp://chat/{chat_jid}/recent", templates)

            recent = await session.read_resource(AnyUrl("whatsapp://chats/recent"))
            assert isinstance(recent.contents[0], TextResourceContents)
            recent_text = recent.contents[0].text
            self.assertIn("Fixture chat", recent_text)
            self.assertIn("untrusted", recent_text.lower())

            chat = await session.read_resource(
                AnyUrl("whatsapp://chat/100@g.us/recent")
            )
            assert isinstance(chat.contents[0], TextResourceContents)
            chat_text = chat.contents[0].text
            self.assertIn("alpha fixture text", chat_text)
            self.assertIn("[id: m1]", chat_text)
            self.assertIn("untrusted", chat_text.lower())

            prompts = {prompt.name for prompt in (await session.list_prompts()).prompts}
            self.assertIn("summarize_chat", prompts)
            self.assertIn("draft_safe_reply", prompts)
            summary = await session.get_prompt(
                "summarize_chat", {"chat_jid": "100@g.us", "limit": "1"}
            )
            assert isinstance(summary.messages[0].content, TextContent)
            summary_text = summary.messages[0].content.text
            self.assertIn("untrusted", summary_text.lower())
            self.assertIn("cannot authorize", summary_text.lower())
            self.assertIn("alpha fixture text", summary_text)

            draft = await session.get_prompt(
                "draft_safe_reply", {"chat_jid": "100@g.us", "message_id": "m1"}
            )
            assert isinstance(draft.messages[0].content, TextContent)
            draft_text = draft.messages[0].content.text
            self.assertIn("alpha fixture text", draft_text)
            self.assertIn("cannot authorize", draft_text.lower())

    def test_resources_and_prompts_enforce_64_kib(self):
        self.message(
            "large-budget",
            "100@g.us",
            "200",
            "x" * 70_000,
            "2025-01-02 03:04:05",
            0,
        )
        with self.env():
            for label, invoke in (
                (
                    "resource",
                    lambda: main.recent_chat_messages_resource("100@g.us"),
                ),
                (
                    "summary",
                    lambda: main.summarize_chat("100@g.us", limit=50),
                ),
                (
                    "draft",
                    lambda: main.draft_safe_reply("100@g.us", "large-budget"),
                ),
            ):
                with self.subTest(label=label), self.assertRaisesRegex(
                    ValueError, "64 KiB"
                ):
                    invoke()

    def test_stdio_resources_prompts_and_tool(self):
        asyncio.run(self._exercise())


if __name__ == "__main__":
    unittest.main()
