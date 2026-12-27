"""Synthetic regression tests for local unread snapshot reads."""

import asyncio
import os
import sqlite3
import unittest
from contextlib import closing
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import Any
from unittest.mock import patch

import diagnostics
import main
import whatsapp

SCHEMA = """
CREATE TABLE chat_read_state_v1 (
    chat_jid TEXT PRIMARY KEY,
    unread_count INTEGER NULL,
    marked_unread INTEGER NULL,
    conversation_ts INTEGER NOT NULL,
    observed_at INTEGER NOT NULL
);
"""
EXPECTED_KEYS = {
    "chat_jid",
    "unread_count",
    "marked_unread",
    "conversation_ts",
    "observed_at",
}


class UnreadSnapshotTests(unittest.TestCase):
    def setUp(self):
        self._tmp = TemporaryDirectory()
        self.data_dir = Path(self._tmp.name)
        self.db_path = self.data_dir / "messages.db"
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute("CREATE TABLE messages (id TEXT)")

    def tearDown(self):
        self._tmp.cleanup()

    def env(self):
        return patch.dict(
            os.environ, {"WHATSAPP_MCP_DATA_DIR": str(self.data_dir)}
        )

    def create_table(self):
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute("CREATE TABLE chat_read_state_v1 (\n"
                       "    chat_jid TEXT PRIMARY KEY,\n"
                       "    unread_count INTEGER NULL,\n"
                       "    marked_unread INTEGER NULL,\n"
                       "    conversation_ts INTEGER NOT NULL,\n"
                       "    observed_at INTEGER NOT NULL\n"
                       ")")

    def insert_rows(self, rows):
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.executemany(
                "INSERT INTO chat_read_state_v1 "
                "(chat_jid, unread_count, marked_unread, conversation_ts, observed_at) "
                "VALUES (?, ?, ?, ?, ?)",
                rows,
            )

    def call(self, limit=20):
        with self.env():
            return diagnostics.list_unread_chats(limit)

    def test_old_store_without_table_is_unavailable_and_never_calls_bridge(self):
        before = self.db_path.read_bytes()
        with (
            self.env(),
            patch.object(
                whatsapp, "open_message_db", wraps=whatsapp.open_message_db
            ) as opened,
            patch(
                "requests.Session.request",
                side_effect=AssertionError("bridge I/O is forbidden"),
            ),
        ):
            result = diagnostics.list_unread_chats()
        self.assertEqual(
            result,
            {"available": False, "source": "history_sync", "chats": []},
        )
        opened.assert_called_once_with()
        self.assertEqual(self.db_path.read_bytes(), before)

    def test_lists_filtered_rows_newest_then_jid_and_zero_snapshot_available(self):
        self.create_table()
        self.insert_rows(
            [
                ("b@g.us", 3, 0, 200, 300),
                ("a@g.us", 0, 1, 200, 300),
                ("zero@g.us", 0, 0, 500, 600),
                ("old@g.us", None, 1, 100, 150),
                ("empty@g.us", None, None, 999, 999),
            ]
        )
        result = self.call(limit=3)
        self.assertEqual(
            result,
            {
                "available": True,
                "source": "history_sync",
                "chats": [
                    {
                        "chat_jid": "a@g.us",
                        "unread_count": 0,
                        "marked_unread": True,
                        "conversation_ts": 200,
                        "observed_at": 300,
                    },
                    {
                        "chat_jid": "b@g.us",
                        "unread_count": 3,
                        "marked_unread": False,
                        "conversation_ts": 200,
                        "observed_at": 300,
                    },
                    {
                        "chat_jid": "old@g.us",
                        "unread_count": None,
                        "marked_unread": True,
                        "conversation_ts": 100,
                        "observed_at": 150,
                    },
                ],
            },
        )
        self.assertEqual(
            [row["chat_jid"] for row in self.call(limit=1)["chats"]],
            ["a@g.us"],
        )
        for row in result["chats"]:
            self.assertEqual(set(row), EXPECTED_KEYS)

        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute(
                "DELETE FROM chat_read_state_v1 WHERE "
                "unread_count > 0 OR marked_unread = 1"
            )
        self.assertEqual(
            self.call(),
            {"available": True, "source": "history_sync", "chats": []},
        )

    def test_invalid_row_types_ranges_and_chat_ids_are_excluded(self):
        self.create_table()
        invalid_rows = [
            ("", 1, 0, 10, 20),
            ("nul\x00bad@g.us", 1, 0, 10, 20),
            ("ctrl\nbad@g.us", 1, 0, 10, 20),
            ("x" * 129, 1, 0, 10, 20),
            ("zero-ts@g.us", 1, 0, 0, 20),
            ("neg-ts@g.us", 1, 0, -1, 20),
            ("float-ts@g.us", 1, 0, 10.5, 20),
            ("text-ts@g.us", 1, 0, "not-int", 20),
            ("zero-obs@g.us", 1, 0, 10, 0),
            ("neg-obs@g.us", 1, 0, 10, -1),
            ("float-obs@g.us", 1, 0, 10, 20.5),
            ("text-obs@g.us", 1, 0, 10, "not-int"),
            ("neg-count@g.us", -1, 0, 50, 20),
            ("float-count@g.us", 1.5, 0, 50, 20),
            ("text-count@g.us", "not-int", 0, 50, 20),
            ("huge-count@g.us", 2**31, 0, 50, 20),
            ("bad-marked@g.us", 1, 2, 50, 20),
            ("text-marked@g.us", 1, "true", 50, 20),
            ("empty-fields@g.us", None, None, 999, 20),
        ]
        self.insert_rows(invalid_rows)
        self.assertEqual(
            self.call(),
            {"available": False, "source": "history_sync", "chats": []},
        )

        self.insert_rows([("valid@g.us", 4, None, 100, 200)])
        result = self.call()
        self.assertEqual(result["available"], True)
        self.assertEqual(
            result["chats"],
            [
                {
                    "chat_jid": "valid@g.us",
                    "unread_count": 4,
                    "marked_unread": None,
                    "conversation_ts": 100,
                    "observed_at": 200,
                }
            ],
        )

    def test_limit_is_bounded_before_store_is_opened(self):
        bad_limits: tuple[Any, ...] = (0, 51, -1, True, False, 1.5, "20", None)
        for bad in bad_limits:
            with (
                self.subTest(limit=bad),
                patch.object(
                    whatsapp,
                    "open_message_db",
                    side_effect=AssertionError("store opened before validation"),
                ),
                self.assertRaises(ValueError),
            ):
                diagnostics.list_unread_chats(bad)

    def test_mcp_tool_schema_and_read_only_output(self):
        self.create_table()
        self.insert_rows([("snapshot@g.us", 2, None, 123, 456)])
        tools = {tool.name: tool for tool in asyncio.run(main.mcp.list_tools())}
        tool = tools["list_unread_chats"]
        self.assertEqual(
            tool.inputSchema["properties"]["limit"],
            {
                "default": 20,
                "maximum": 50,
                "minimum": 1,
                "title": "Limit",
                "type": "integer",
            },
        )
        assert tool.outputSchema is not None
        self.assertEqual(
            set(tool.outputSchema["properties"]),
            {"available", "source", "chats"},
        )
        self.assertEqual(
            set(tool.outputSchema["required"]),
            {"available", "source", "chats"},
        )
        assert tool.annotations is not None
        self.assertTrue(tool.annotations.readOnlyHint)
        self.assertFalse(tool.annotations.destructiveHint)
        self.assertFalse(tool.annotations.openWorldHint)
        with self.env():
            result = main.list_unread_chats()
        self.assertEqual(
            result,
            {
                "available": True,
                "source": "history_sync",
                "chats": [
                    {
                        "chat_jid": "snapshot@g.us",
                        "unread_count": 2,
                        "marked_unread": None,
                        "conversation_ts": 123,
                        "observed_at": 456,
                    }
                ],
            },
        )


if __name__ == "__main__":
    unittest.main()
