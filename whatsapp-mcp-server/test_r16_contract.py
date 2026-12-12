"""R16 contract checks layered on the R11 store and wire formats."""

import sqlite3
import unittest
from contextlib import closing
from unittest.mock import patch

import whatsapp
from test_store import StoreTestCase


class MessageTypeContractTests(StoreTestCase):
    def media(self, message_id, chat_jid, content, timestamp, media_type, is_from_me=0):
        self.message(message_id, chat_jid, "200@s.whatsapp.net", content, timestamp, is_from_me)
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute(
                "UPDATE messages SET media_type = ? WHERE id = ? AND chat_jid = ?",
                (media_type, message_id, chat_jid),
            )

    def queries(self, **kwargs):
        opened = []
        original = whatsapp.open_message_db

        def traced_open():
            conn = original()
            conn.set_trace_callback(opened.append)
            return conn

        with patch.object(whatsapp, "open_message_db", traced_open), self.store_env():
            text = whatsapp.list_messages(**kwargs)
        return text, opened

    def test_type_filter_excludes_other_targets_but_keeps_context(self):
        self.chat("type@g.us", "Type chat", "2025-01-01 00:04:00")
        self.message("before", "type@g.us", "200", "Context before", "2025-01-01 00:00:00")
        self.media("image", "type@g.us", "Image body", "2025-01-01 00:01:00", "image")
        self.message("after", "type@g.us", "200", "Context after", "2025-01-01 00:02:00")
        self.media("video", "type@g.us", "Video body", "2025-01-01 00:03:00", "video")

        text, opened = self.queries(
            message_type="image",
            include_context=True,
            context_before=1,
            context_after=1,
        )

        self.assertIn("Image body", text)
        self.assertIn("Context before", text)
        self.assertIn("Context after", text)
        self.assertNotIn("Video body", text)
        self.assertEqual(len(opened), 5)
        self.assertTrue(all(query.lstrip().upper().startswith("SELECT") for query in opened))

    def test_type_filter_batches_names_on_a_page(self):
        self.chat("count@g.us", "Count chat", "2025-01-01 00:03:00")
        for index in range(3):
            self.media(
                f"image-{index}",
                "count@g.us",
                f"Image {index}",
                f"2025-01-01 00:0{index}:00",
                "image",
            )

        text, opened = self.queries(message_type="image", include_context=False, limit=10)

        for index in range(3):
            self.assertIn(f"Image {index}", text)
        self.assertEqual(len(opened), 2)
        self.assertIn("FROM messages", opened[0])
        self.assertIn("FROM chats", opened[1])

    def test_type_filter_rejects_unknown_before_opening_store(self):
        with (
            patch.object(whatsapp, "open_message_db", side_effect=AssertionError("opened store")),
            self.store_env(),
            self.assertRaises(ValueError),
        ):
            whatsapp.list_messages(message_type="sticker", include_context=False)


class ContextBatchContractTests(StoreTestCase):
    def add_batch_chat(self):
        self.chat("batch@g.us", "Batch", "2025-01-01 00:00:05")
        for i in range(6):
            self.message(
                f"m{i}",
                "batch@g.us",
                "1",
                f"Message {i}",
                f"2025-01-01T00:00:0{i}+00:00",
            )

    def expected_context(self, targets, before, after):
        messages = []
        with self.store_env():
            for message_id, chat_jid in targets:
                context = whatsapp.get_message_context(
                    message_id, before=before, after=after, chat_jid=chat_jid
                )
                messages.extend(context.before)
                messages.append(context.message)
                messages.extend(context.after)
            return whatsapp.format_messages_list(messages)

    def traced_context(self, **kwargs):
        queries = []
        original = whatsapp.open_message_db

        def traced_open():
            conn = original()
            conn.set_trace_callback(queries.append)
            return conn

        with patch.object(whatsapp, "open_message_db", side_effect=traced_open), self.store_env():
            text = whatsapp.list_messages(include_context=True, **kwargs)
        return text, queries

    def test_context_page_batches_position_reads_without_changing_output(self):
        self.add_batch_chat()
        text, queries = self.traced_context(
            chat_jid="batch@g.us", limit=4, context_before=1, context_after=1
        )
        expected = self.expected_context(
            [
                ("m5", "batch@g.us"),
                ("m4", "batch@g.us"),
                ("m3", "batch@g.us"),
                ("m2", "batch@g.us"),
            ],
            before=1,
            after=1,
        )
        self.assertEqual(text, expected)
        selects = [q for q in queries if q.lstrip().upper().startswith("SELECT")]
        self.assertLessEqual(len(selects), 4, queries)
        self.assertFalse(any("WHERE messages.id = ?" in q for q in selects), queries)

    def test_context_page_allows_exact_ranked_row_cap(self):
        self.add_batch_chat()
        with patch.object(whatsapp, "_CONTEXT_MAX_RANKED_ROWS", 6):
            text, queries = self.traced_context(
                chat_jid="batch@g.us", limit=2, context_before=1, context_after=1
            )
        expected = self.expected_context(
            [("m5", "batch@g.us"), ("m4", "batch@g.us")],
            before=1,
            after=1,
        )
        self.assertEqual(text, expected)
        selects = [q for q in queries if q.lstrip().upper().startswith("SELECT")]
        self.assertLessEqual(len(selects), 4, queries)
        self.assertFalse(any("WHERE messages.id = ?" in q for q in selects), queries)

    def test_context_page_handles_mixed_chats_duplicate_ids_and_ties(self):
        self.chat("mix-a@g.us", "Mix A", "2025-01-01 00:00:03")
        self.chat("mix-b@g.us", "Mix B", "2025-01-01 00:00:04")
        self.message("a1", "mix-a@g.us", "1", "A older", "2025-01-01T00:00:01+00:00")
        self.message("b1", "mix-b@g.us", "2", "B older", "2025-01-01T00:00:01+00:00")
        self.message("shared", "mix-a@g.us", "1", "A shared", "2025-01-01T00:00:02+00:00")
        self.message("shared", "mix-b@g.us", "2", "B shared", "2025-01-01T00:00:02+00:00")
        self.message("a3", "mix-a@g.us", "1", "A newer", "2025-01-01T00:00:03+00:00")
        self.message("b3", "mix-b@g.us", "2", "B newer", "2025-01-01T00:00:04+00:00")

        with patch.object(whatsapp, "_CONTEXT_CHAT_BATCH_SIZE", 2):
            text, queries = self.traced_context(
                limit=4, context_before=2, context_after=2
            )
        expected = self.expected_context(
            [
                ("b3", "mix-b@g.us"),
                ("a3", "mix-a@g.us"),
                ("shared", "mix-b@g.us"),
                ("shared", "mix-a@g.us"),
            ],
            before=2,
            after=2,
        )
        self.assertEqual(text, expected)
        selects = [q for q in queries if q.lstrip().upper().startswith("SELECT")]
        self.assertLessEqual(len(selects), 4, queries)
        self.assertFalse(any("WHERE messages.id = ?" in q for q in selects), queries)

    def test_context_page_preserves_invalid_target_failure(self):
        self.chat("invalid@g.us", "Invalid", "2025-01-01 00:00:00")
        self.message(
            "bad",
            "invalid@g.us",
            "1",
            "Bad target",
            "2025-01-01T00:00:00+00:00:30",
        )
        with self.store_env(), self.assertRaisesRegex(ValueError, "invalid timestamp"):
            whatsapp.list_messages(chat_jid="invalid@g.us", include_context=True)

    def test_context_page_preserves_negative_context_limit(self):
        self.add_batch_chat()
        for before, after in ((-1, 1), (1, -1)):
            with self.subTest(before=before, after=after):
                text, _ = self.traced_context(
                    chat_jid="batch@g.us",
                    limit=2,
                    context_before=before,
                    context_after=after,
                )
                expected = self.expected_context(
                    [("m5", "batch@g.us"), ("m4", "batch@g.us")],
                    before=before,
                    after=after,
                )
                self.assertEqual(text, expected)

    def test_context_page_preserves_asymmetric_bounds(self):
        self.add_batch_chat()
        for before, after in ((0, 5), (5, 0)):
            with self.subTest(before=before, after=after):
                text, _ = self.traced_context(
                    chat_jid="batch@g.us",
                    limit=2,
                    context_before=before,
                    context_after=after,
                )
                expected = self.expected_context(
                    [("m5", "batch@g.us"), ("m4", "batch@g.us")],
                    before=before,
                    after=after,
                )
                self.assertEqual(text, expected)

    def test_context_page_handles_nullable_legacy_neighbor_ids(self):
        self.chat("legacy@g.us", "Legacy", "2025-01-01 00:00:06")
        self.message("m6", "legacy@g.us", "1", "Message 6", "2025-01-01T00:00:06+00:00")
        self.message(None, "legacy@g.us", "1", "Legacy null id", "2025-01-01T00:00:05+00:00")
        self.message("m5", "legacy@g.us", "1", "Message 5", "2025-01-01T00:00:05+00:00")
        self.message("m4", "legacy@g.us", "1", "Message 4", "2025-01-01T00:00:04+00:00")

        text, _ = self.traced_context(
            chat_jid="legacy@g.us", limit=2, context_before=1, context_after=0
        )
        expected = self.expected_context(
            [("m6", "legacy@g.us"), ("m5", "legacy@g.us")],
            before=1,
            after=0,
        )
        self.assertEqual(text, expected)

    def test_context_page_preserves_empty_chat_ambiguous_id_failure(self):
        self.chat("", "Empty chat", "2025-01-01 00:00:02")
        self.chat("other@g.us", "Other chat", "2025-01-01 00:00:03")
        self.message("dup", "", "1", "Empty duplicate", "2025-01-01T00:00:02+00:00")
        self.message("x", "", "1", "Empty sibling", "2025-01-01T00:00:01+00:00")
        self.message("dup", "other@g.us", "2", "Other duplicate", "2025-01-01T00:00:03+00:00")

        with self.store_env(), self.assertRaisesRegex(
            ValueError, "exists in multiple chats; provide chat_jid"
        ):
            whatsapp.list_messages(limit=2, include_context=True)

    def test_context_page_falls_back_when_chat_cap_is_exceeded(self):
        self.chat("cap-a@g.us", "Cap A", "2025-01-01 00:00:01")
        self.chat("cap-b@g.us", "Cap B", "2025-01-01 00:00:02")
        self.message("a1", "cap-a@g.us", "1", "A", "2025-01-01T00:00:01+00:00")
        self.message("b1", "cap-b@g.us", "2", "B", "2025-01-01T00:00:02+00:00")

        with patch.object(whatsapp, "_CONTEXT_CHAT_BATCH_SIZE", 1):
            text, queries = self.traced_context(
                limit=2, context_before=1, context_after=1
            )
        expected = self.expected_context(
            [("b1", "cap-b@g.us"), ("a1", "cap-a@g.us")], before=1, after=1
        )
        self.assertEqual(text, expected)
        selects = [q for q in queries if q.lstrip().upper().startswith("SELECT")]
        self.assertTrue(any("WHERE messages.id = " in q for q in selects), queries)

    def test_context_page_falls_back_when_ranked_rows_exceed_the_cap(self):
        self.add_batch_chat()
        with patch.object(whatsapp, "_CONTEXT_MAX_RANKED_ROWS", 5):
            text, _ = self.traced_context(
                chat_jid="batch@g.us", limit=2, context_before=1, context_after=1
            )
        expected = self.expected_context(
            [("m5", "batch@g.us"), ("m4", "batch@g.us")],
            before=1,
            after=1,
        )
        self.assertEqual(text, expected)

    def test_context_batch_leaves_no_reader_transaction_or_writer_lock(self):
        self.add_batch_chat()
        writer = None
        conn = None
        try:
            with self.store_env():
                conn = whatsapp.open_message_db()
            cursor = conn.cursor()
            # pi-lens-ignore: python-sql-injection -- fixed test SQL fragments
            cursor.execute(
                whatsapp._MESSAGE_SELECT
                + " WHERE messages.chat_jid = ?"
                + " ORDER BY whatsapp_utc_key(messages.timestamp) DESC, messages.id DESC"
                + " LIMIT 3",
                ("batch@g.us",),
            )
            targets = [whatsapp._message_from_row(row) for row in cursor.fetchall()]
            contexts = whatsapp._load_message_contexts(conn, targets, 1, 1)
            self.assertIsNotNone(contexts)
            self.assertFalse(conn.in_transaction)

            writer = sqlite3.connect(self.db_path, timeout=0.2)
            writer.execute(
                "INSERT INTO messages "
                "(id, chat_jid, sender, content, timestamp, is_from_me) "
                "VALUES (?, ?, ?, ?, ?, ?)",
                ("writer", "batch@g.us", "1", "Writer body",
                 "2025-01-01T00:00:06+00:00", 0),
            )
            writer.commit()
            self.assertFalse(conn.in_transaction)
        finally:
            if writer is not None:
                writer.close()
            if conn is not None:
                conn.close()

    def test_direct_context_query_count_is_unchanged(self):
        self.add_batch_chat()
        queries = []
        original = whatsapp.open_message_db

        def traced_open():
            conn = original()
            conn.set_trace_callback(queries.append)
            return conn

        with patch.object(whatsapp, "open_message_db", side_effect=traced_open), self.store_env():
            whatsapp.get_message_context("m2", before=1, after=1)
        selects = [q for q in queries if q.lstrip().upper().startswith("SELECT")]
        self.assertEqual(len(selects), 3, queries)


if __name__ == "__main__":
    unittest.main()
