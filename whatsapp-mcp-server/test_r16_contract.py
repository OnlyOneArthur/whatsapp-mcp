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


if __name__ == "__main__":
    unittest.main()
