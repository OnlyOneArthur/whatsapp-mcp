"""Synthetic regression tests for keyset-paged message read helpers."""

import base64
import hashlib
import os
import sqlite3
import unittest
from contextlib import closing
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

import message_pages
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


class MessagePagesTestCase(unittest.TestCase):
    def setUp(self):
        self._tmp = TemporaryDirectory()
        self.data_dir = Path(self._tmp.name)
        self.db_path = self.data_dir / "messages.db"
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.executescript(SCHEMA)

    def tearDown(self):
        self._tmp.cleanup()

    def add_message(
        self,
        message_id,
        chat_jid,
        content,
        timestamp,
        sender="sender@s.whatsapp.net",
        is_from_me=0,
        media_type=None,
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

    def call(self, name, *args, **kwargs):
        with patch.dict(
            os.environ, {"WHATSAPP_MCP_DATA_DIR": str(self.data_dir)}
        ):
            return getattr(message_pages, name)(*args, **kwargs)

    def assert_no_store_open(self, callable_, *args, **kwargs):
        with (
            patch.object(
                whatsapp,
                "open_message_db",
                side_effect=AssertionError("store opened before validation"),
            ),
            self.assertRaises(ValueError),
        ):
            callable_(*args, **kwargs)


class ListMessagesPageTests(MessagePagesTestCase):
    def test_descending_ties_nanoseconds_omissions_and_last_cursor(self):
        chat = "tie@g.us"
        self.add_message("m-old", chat, "old", "2025-01-01T00:00:00.000000100Z")
        self.add_message("m-new", chat, "new", "2025-01-01T00:00:00.000000900Z")
        self.add_message("b", chat, "tie b", "2025-01-01T00:00:01+00:00")
        self.add_message("a", chat, "tie a", "2025-01-01T02:00:01+02:00")
        self.add_message("c", chat, "tie c", "2025-01-01T00:00:01.000000000Z")
        self.add_message("bad-ts", chat, "bad timestamp", "not-a-timestamp")
        self.add_message("", chat, "empty id", "2025-01-01T00:00:02Z")
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute(
                "INSERT INTO messages (id, chat_jid, content, timestamp) "
                "VALUES (NULL, ?, 'null id', '2025-01-01T00:00:03Z')",
                (chat,),
            )

        first = self.call("list_messages_page", chat_jid=chat, limit=2)
        self.assertEqual(
            [m["id"] for m in first["messages"]],
            ["c", "b"],
        )
        self.assertTrue(first["has_more"])
        self.assertIsNotNone(first["next_cursor"])
        rec = first["messages"][0]
        self.assertEqual(
            set(rec),
            {"id", "chat_jid", "sender", "text", "timestamp", "from_me", "media_type"},
        )
        self.assertEqual(rec["timestamp"], "2025-01-01T00:00:01.000000000Z")
        self.assertEqual(rec["from_me"], False)
        self.assertEqual(rec["media_type"], "")

        second = self.call(
            "list_messages_page",
            chat_jid=chat,
            cursor=first["next_cursor"],
            limit=2,
        )
        self.assertEqual([m["id"] for m in second["messages"]], ["a", "m-new"])
        self.assertTrue(second["has_more"])

        third = self.call(
            "list_messages_page",
            chat_jid=chat,
            cursor=second["next_cursor"],
            limit=2,
        )
        self.assertEqual([m["id"] for m in third["messages"]], ["m-old"])
        self.assertFalse(third["has_more"])
        self.assertIsNotNone(third["next_cursor"])

        empty = self.call(
            "list_messages_page",
            chat_jid=chat,
            cursor=third["next_cursor"],
            limit=2,
        )
        self.assertEqual(empty["messages"], [])
        self.assertFalse(empty["has_more"])
        self.assertEqual(empty["next_cursor"], third["next_cursor"])

        no_cursor_empty = self.call(
            "list_messages_page", chat_jid="missing@g.us"
        )
        self.assertEqual(no_cursor_empty, {"messages": [], "next_cursor": None, "has_more": False})

    def test_cross_chat_keyset_and_chat_binding(self):
        self.add_message("same", "a@g.us", "chat a", "2025-01-01T00:00:00Z")
        self.add_message("same", "b@g.us", "chat b", "2025-01-01T00:00:00Z")
        self.add_message("z", "a@g.us", "older", "2024-12-31T23:59:59Z")

        page1 = self.call("list_messages_page", limit=1)
        self.assertEqual(
            [(m["id"], m["chat_jid"]) for m in page1["messages"]],
            [("same", "b@g.us")],
        )
        page2 = self.call(
            "list_messages_page", cursor=page1["next_cursor"], limit=1
        )
        self.assertEqual(
            [(m["id"], m["chat_jid"]) for m in page2["messages"]],
            [("same", "a@g.us")],
        )
        page3 = self.call(
            "list_messages_page", cursor=page2["next_cursor"], limit=1
        )
        self.assertEqual(
            [(m["id"], m["chat_jid"]) for m in page3["messages"]],
            [("z", "a@g.us")],
        )

        filtered = self.call("list_messages_page", chat_jid="a@g.us", limit=10)
        self.assertEqual(
            [(m["id"], m["chat_jid"]) for m in filtered["messages"]],
            [("same", "a@g.us"), ("z", "a@g.us")],
        )

        cursor_a = filtered["next_cursor"]
        with self.assertRaises(ValueError):
            self.call(
                "list_messages_page",
                chat_jid="b@g.us",
                cursor=cursor_a,
            )
        with self.assertRaises(ValueError):
            self.call("list_messages_page", cursor=cursor_a)

    def test_chat_filter_does_not_normalize_unrelated_chat_rows(self):
        target = "target@g.us"
        self.add_message("t1", target, "one", "2025-01-01T00:00:01Z")
        self.add_message("t2", target, "two", "2025-01-01T00:00:02Z")
        for index in range(300):
            self.add_message(
                f"other-{index}",
                f"other-{index}@g.us",
                "unrelated",
                "2025-01-01T00:00:03Z",
            )
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute(
                "CREATE INDEX messages_chat_jid_idx ON messages(chat_jid)"
            )

        original = whatsapp.open_message_db
        for name, args, expected in (
            ("list_messages_page", (), ["t2", "t1"]),
            (
                "get_messages_since",
                ("2025-01-01T00:00:00Z",),
                ["t1", "t2"],
            ),
        ):
            calls = [0]

            def traced_open():
                conn = original()

                def counted(value, counter=calls):
                    counter[0] += 1
                    return whatsapp._whatsapp_utc_key(value)

                conn.create_function("whatsapp_utc_key", 1, counted)
                return conn

            with (
                patch.object(
                    whatsapp, "open_message_db", side_effect=traced_open
                ),
                patch.dict(
                    os.environ,
                    {"WHATSAPP_MCP_DATA_DIR": str(self.data_dir)},
                ),
            ):
                page = getattr(message_pages, name)(
                    *args, chat_jid=target, limit=20
                )
            self.assertEqual([m["id"] for m in page["messages"]], expected)
            self.assertLess(calls[0], 20)

    def test_nul_identifiers_are_excluded_before_limit(self):
        chat = "target@g.us"
        self.add_message("valid", chat, "good", "2025-01-01T00:00:01Z")
        self.add_message(
            "nul\x00id" + "x" * 200,
            chat,
            "long nul id",
            "2025-01-01T00:00:02Z",
        )
        self.add_message(
            "short\x00id",
            chat,
            "short nul id",
            "2025-01-01T00:00:03Z",
        )
        self.add_message(
            "other",
            "bad\x00chat" + "x" * 200,
            "nul chat",
            "2025-01-01T00:00:04Z",
        )

        page = self.call("list_messages_page", chat_jid=chat, limit=1)
        self.assertEqual([m["id"] for m in page["messages"]], ["valid"])
        self.assertFalse(page["has_more"])

        unfiltered = self.call("list_messages_page", limit=1)
        self.assertEqual(
            [(m["id"], m["chat_jid"]) for m in unfiltered["messages"]],
            [("valid", chat)],
        )

    def test_large_text_is_not_silently_truncated(self):
        text = "x" * 70_000
        self.add_message("long", "long@g.us", text, "2025-01-01T00:00:00Z")
        page = self.call("list_messages_page", chat_jid="long@g.us")
        self.assertEqual(page["messages"][0]["text"], text)


    def test_128_astral_character_ids_roundtrip_cursors_under_limit(self):
        chat = "😀" * 128
        message_id = "🚀" * 128
        self.add_message(message_id, chat, "astral", "2025-01-01T00:00:01Z")

        page = self.call("list_messages_page", chat_jid=chat, limit=1)
        self.assertEqual([m["id"] for m in page["messages"]], [message_id])
        self.assertIsNotNone(page["next_cursor"])
        self.assertLessEqual(len(page["next_cursor"]), 4096)
        follow = self.call(
            "list_messages_page",
            chat_jid=chat,
            cursor=page["next_cursor"],
            limit=1,
        )
        self.assertEqual(follow["messages"], [])
        self.assertEqual(follow["next_cursor"], page["next_cursor"])

        since = self.call(
            "get_messages_since",
            "2025-01-01T00:00:00Z",
            chat_jid=chat,
            limit=1,
        )
        self.assertEqual([m["id"] for m in since["messages"]], [message_id])
        self.assertIsNotNone(since["next_cursor"])
        self.assertLessEqual(len(since["next_cursor"]), 4096)
        since_follow = self.call(
            "get_messages_since",
            "2025-01-01T00:00:00Z",
            chat_jid=chat,
            cursor=since["next_cursor"],
            limit=1,
        )
        self.assertEqual(since_follow["messages"], [])
        self.assertEqual(since_follow["next_cursor"], since["next_cursor"])

    def test_unusable_overlong_stored_ids_are_omitted_safely(self):
        self.add_message("ok", "good@g.us", "good", "2025-01-01T00:00:01Z")
        self.add_message("x" * 129, "good@g.us", "long id", "2025-01-01T00:00:02Z")
        self.add_message("ok2", "c" * 129, "long chat", "2025-01-01T00:00:03Z")

        page = self.call("list_messages_page", limit=10)
        self.assertEqual(
            [(m["id"], m["chat_jid"]) for m in page["messages"]],
            [("ok", "good@g.us")],
        )
        self.assertFalse(page["has_more"])
        self.assertLessEqual(len(page["next_cursor"]), 4096)

    def test_invalid_nested_json_and_unicode_cursors_are_sanitized(self):
        def signed(payload: bytes) -> str:
            raw = (
                len(payload).to_bytes(2, "big")
                + payload
                + hashlib.sha256(payload).digest()
            )
            return base64.urlsafe_b64encode(raw).decode("ascii")

        payloads = [
            b'{"v": 1, "x": [}',
            b'{"v":' + b"[" * 2000 + b"]" * 2000 + b"}",
            b'{"v": "\xff"}',
            b'{"v":1,"d":"desc","c":null,"a":null,"k":"2025-01-01T00:00:00.000000000Z","i":"\\ud800","j":"x"}',
            b'{"v": 1, "nested": {"a": {"b": 1}}}',
        ]
        for payload in payloads:
            cursor = signed(payload)
            with self.subTest(payload=payload[:20]):
                with self.assertRaises(ValueError) as raised:
                    self.call("list_messages_page", cursor=cursor)
                message = str(raised.exception)
                self.assertEqual(message, "Invalid message cursor")
                self.assertNotIn("\\xff", message)
                self.assertNotIn(cursor[:20], message)


class SinceMessagesPageTests(MessagePagesTestCase):
    def test_strict_after_ascending_ties_checkpoint_and_inserts(self):
        chat = "inc@g.us"
        self.add_message("at-bound", chat, "bound", "2025-01-01T00:00:00Z")
        self.add_message("tie-a", chat, "A", "2025-01-01T00:00:01.100000000Z")
        self.add_message("tie-b", chat, "B", "2025-01-01T00:00:01.100000000Z")
        self.add_message("tie-c", chat, "C", "2025-01-01T00:00:01.900000000Z")

        page1 = self.call(
            "get_messages_since",
            "2025-01-01T00:00:00Z",
            chat_jid=chat,
            limit=2,
        )
        self.assertEqual([m["id"] for m in page1["messages"]], ["tie-a", "tie-b"])
        self.assertTrue(page1["has_more"])

        # A late insert after the emitted cursor must be picked up; inserts
        # before the cursor are not backfilled.
        self.add_message("late-before", chat, "before", "2025-01-01T00:00:00.500Z")
        self.add_message("late-after", chat, "after", "2025-01-01T00:00:01.500Z")

        page2 = self.call(
            "get_messages_since",
            "2025-01-01T00:00:00Z",
            chat_jid=chat,
            cursor=page1["next_cursor"],
            limit=2,
        )
        self.assertEqual(
            [m["id"] for m in page2["messages"]], ["late-after", "tie-c"]
        )
        self.assertFalse(page2["has_more"])

        checkpoint = page2["next_cursor"]
        self.assertIsNotNone(checkpoint)
        empty = self.call(
            "get_messages_since",
            "2025-01-01T00:00:00Z",
            chat_jid=chat,
            cursor=checkpoint,
            limit=2,
        )
        self.assertEqual(empty["messages"], [])
        self.assertFalse(empty["has_more"])
        self.assertEqual(empty["next_cursor"], checkpoint)

        self.add_message("new", chat, "new", "2025-01-01T00:00:02Z")
        polled = self.call(
            "get_messages_since",
            "2025-01-01T00:00:00Z",
            chat_jid=chat,
            cursor=checkpoint,
            limit=2,
        )
        self.assertEqual([m["id"] for m in polled["messages"]], ["new"])
        self.assertFalse(polled["has_more"])
        self.assertIsNotNone(polled["next_cursor"])

        empty_no_cursor = self.call(
            "get_messages_since",
            "2030-01-01T00:00:00Z",
            chat_jid=chat,
        )
        self.assertEqual(
            empty_no_cursor,
            {"messages": [], "next_cursor": None, "has_more": False},
        )

    def test_cursor_bound_to_normalized_after_and_direction(self):
        self.add_message("m1", "c@g.us", "one", "2025-01-01T00:00:01Z")
        self.add_message("m2", "c@g.us", "two", "2025-01-01T00:00:02Z")
        page = self.call(
            "get_messages_since",
            "2025-01-01T00:00:00Z",
            chat_jid="c@g.us",
            limit=1,
        )
        cursor = page["next_cursor"]
        self.assertIsNotNone(cursor)

        equivalent = self.call(
            "get_messages_since",
            "2024-12-31T19:00:00-05:00",
            chat_jid="c@g.us",
            cursor=cursor,
            limit=1,
        )
        self.assertEqual([m["id"] for m in equivalent["messages"]], ["m2"])

        with self.assertRaises(ValueError):
            self.call(
                "get_messages_since",
                "2025-01-01T00:00:01Z",
                chat_jid="c@g.us",
                cursor=cursor,
            )
        with self.assertRaises(ValueError):
            self.call(
                "get_messages_since",
                "2025-01-01T00:00:00Z",
                chat_jid="other@g.us",
                cursor=cursor,
            )
        with self.assertRaises(ValueError):
            self.call("list_messages_page", cursor=cursor)


class ExactLookupAndValidationTests(MessagePagesTestCase):
    def test_get_message_by_id_exact_pair_and_invalid_timestamp(self):
        self.add_message(
            "dup",
            "chat-a@g.us",
            "A",
            "2025-01-01T00:00:00.123456789Z",
            is_from_me=1,
            media_type="image",
        )
        self.add_message("dup", "chat-b@g.us", "B", "2025-01-01T00:00:01Z")
        self.add_message("bad", "chat-a@g.us", "bad", "invalid")

        a = self.call("get_message_by_id", "chat-a@g.us", "dup")
        b = self.call("get_message_by_id", "chat-b@g.us", "dup")
        self.assertEqual(a["text"], "A")
        self.assertEqual(a["from_me"], True)
        self.assertEqual(a["media_type"], "image")
        self.assertEqual(a["timestamp"], "2025-01-01T00:00:00.123456789Z")
        self.assertEqual(b["text"], "B")
        self.assertIsNone(self.call("get_message_by_id", "chat-a@g.us", "missing"))
        self.assertIsNone(self.call("get_message_by_id", "chat-b@g.us", "dup-b"))
        self.assertIsNone(self.call("get_message_by_id", "chat-a@g.us", "bad"))

        # Parameterized lookup must not treat input as SQL.
        self.assertIsNone(
            self.call(
                "get_message_by_id",
                "x' OR '1'='1",
                "dup",
            )
        )
        self.assertIsNone(
            self.call("get_message_by_id", "chat-a@g.us", "ok\x00bad")
        )
        injected = self.call(
            "list_messages_page", chat_jid="x' OR '1'='1", limit=10
        )
        self.assertEqual(injected["messages"], [])

    def test_validation_rejects_before_opening_store(self):
        for limit in (0, 51, True, "20", None):
            self.assert_no_store_open(
                message_pages.list_messages_page, limit=limit
            )
        for chat_jid in ("", "x" * 129, 5):
            self.assert_no_store_open(
                message_pages.list_messages_page, chat_jid=chat_jid
            )
        for after in ("", "not-a-date", None):
            self.assert_no_store_open(
                message_pages.get_messages_since, after
            )
        for chat_jid, message_id in (
            ("", "id"),
            ("chat", ""),
            ("x" * 129, "id"),
            ("chat", "x" * 129),
            (1, "id"),
            ("chat", 1),
        ):
            self.assert_no_store_open(
                message_pages.get_message_by_id, chat_jid, message_id
            )
        for cursor in ("", "garbage", "x" * 4097, 123):
            self.assert_no_store_open(
                message_pages.list_messages_page, cursor=cursor
            )

    def test_tampered_cursor_rejected(self):
        self.add_message("m1", "c@g.us", "one", "2025-01-01T00:00:01Z")
        cursor = self.call("list_messages_page", chat_jid="c@g.us")[
            "next_cursor"
        ]
        self.assertIsNotNone(cursor)
        replacements = {
            "0": "1",
            "1": "0",
            "A": "B",
            "B": "A",
        }
        for index, char in enumerate(cursor):
            replacement = replacements.get(char, char)
            if replacement == char:
                replacement = "A" if char != "A" else "B"
            mutated = cursor[:index] + replacement + cursor[index + 1 :]
            with self.subTest(index=index), self.assertRaises(ValueError):
                self.call(
                    "list_messages_page",
                    chat_jid="c@g.us",
                    cursor=mutated,
                )
        with self.assertRaises(ValueError):
            self.call(
                "list_messages_page",
                chat_jid="c@g.us",
                cursor=cursor + "A",
            )

    def test_store_errors_are_sanitized(self):
        def fail_open():
            raise sqlite3.OperationalError("secret=/private/path/messages.db")

        with (
            patch.object(whatsapp, "open_message_db", side_effect=fail_open),
            self.assertRaises(whatsapp.MessageStoreError) as raised,
        ):
            message_pages.list_messages_page()
        self.assertEqual(str(raised.exception), "Message database read failed")
        self.assertNotIn("secret", str(raised.exception))
        self.assertNotIn("/private", str(raised.exception))
        self.assertIsNone(raised.exception.__cause__)


if __name__ == "__main__":
    unittest.main()
