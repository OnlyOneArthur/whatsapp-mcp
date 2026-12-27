"""Synthetic regression tests for the read-only message store.

These tests deliberately exercise the Python query layer directly.  They never
open a live WhatsApp session and every database is created below a temporary
directory.
"""

import json
import os
import sqlite3
import unittest
from contextlib import closing, contextmanager
from datetime import datetime
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import Any, ClassVar, cast
from unittest.mock import patch

from pydantic import TypeAdapter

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


class StoreTestCase(unittest.TestCase):
    def setUp(self):
        self._tmp = TemporaryDirectory()
        self.data_dir = Path(self._tmp.name)
        self.db_path = self.data_dir / "messages.db"
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.executescript(SCHEMA)

    def tearDown(self):
        self._tmp.cleanup()

    @contextmanager
    def store_env(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_DATA_DIR": str(self.data_dir)}):
            yield

    def chat(self, jid, name, last_message_time):
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute(
                "INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
                (jid, name, last_message_time),
            )

    def message(self, message_id, chat_jid, sender, content, timestamp, is_from_me=0, media_type=None):
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.execute(
                "INSERT INTO messages "
                "(id, chat_jid, sender, content, timestamp, is_from_me, media_type) "
                "VALUES (?, ?, ?, ?, ?, ?, ?)",
                (message_id, chat_jid, sender, content, timestamp, is_from_me, media_type),
            )

    def list_text(self, **kwargs):
        with self.store_env():
            return whatsapp.list_messages(include_context=False, **kwargs)

    def get_context(self, message_id: str, **kwargs: Any) -> whatsapp.MessageContext:
        with self.store_env():
            return cast(Any, whatsapp.get_message_context)(message_id, **kwargs)


class DateTimeAndOrderingTests(StoreTestCase):
    def test_filters_compare_instants_not_text(self):
        self.chat("offset@g.us", "Offset", "2025-01-01 00:00:00")
        self.message("offset", "offset@g.us", "1", "Offset before UTC midnight", "2025-01-01T00:00:00+02:00")
        self.message("utc", "offset@g.us", "1", "UTC after midnight", "2025-01-01T00:00:01+00:00")

        text = self.list_text(chat_jid="offset@g.us", after="2025-01-01")
        self.assertNotIn("Offset before UTC midnight", text)
        self.assertIn("UTC after midnight", text)

    def test_basic_time_bounds_preserve_milliseconds(self):
        self.chat("basic@g.us", "Basic", "2025-01-01T12:34:56.750Z")
        self.message("below", "basic@g.us", "1", "Below the bound", "2025-01-01T12:34:56.250Z")
        self.message("above", "basic@g.us", "1", "Above the bound", "2025-01-01T12:34:56.750Z")

        for bound in (
            "2025-01-01T123456.500Z",
            "20250101T143456,500+0200",
            "2025-01-01.123456.500Z",
            "2025-W01-3,123456.500Z",
        ):
            with self.subTest(bound=bound):
                after = self.list_text(chat_jid="basic@g.us", after=bound)
                before = self.list_text(chat_jid="basic@g.us", before=bound)
                self.assertIn("Above the bound", after)
                self.assertNotIn("Below the bound", after)
                self.assertIn("Below the bound", before)
                self.assertNotIn("Above the bound", before)

        for bound in (
            "2025-01-01.123456Z",
            "2025-01-01T12:34Z",
            "20250101T1434+0200",
            "2025-01-01T12Z",
        ):
            with self.subTest(bound=bound):
                after = self.list_text(chat_jid="basic@g.us", after=bound)
                self.assertIn("Below the bound", after)
                self.assertIn("Above the bound", after)

    def test_date_bounds_reject_ambiguous_fractions_and_invalid_offset_minutes(self):
        for bound in (
            "2025-01-01T12:34.5Z",
            "20250101T1234,5+0200",
            "2025-W01-2T2230.123456789Z",
            "2025-01-01T12.5Z",
            "2025-W01-3.12,5Z",
            "2025-01-01T12:34:00+00:60",
            "20250101T123400-0060",
        ):
            for field in ("after", "before"):
                with (
                    self.subTest(field=field, bound=bound),
                    self.assertRaisesRegex(ValueError, rf"Invalid ISO-8601 date for '{field}'$"),
                ):
                    self.list_text(**{field: bound})

    def test_ordering_uses_instants_then_ids(self):
        self.chat("tie@g.us", "Tie", "2025-01-01 00:00:00")
        self.message("tie-a", "tie@g.us", "1", "Tie A", "2025-01-01T00:30:00+00:00")
        self.message("tie-z", "tie@g.us", "1", "Tie Z", "2025-01-01T02:30:00+02:00")
        self.message("early", "tie@g.us", "1", "Early", "2025-01-01T00:15:00+00:00")

        text = self.list_text(chat_jid="tie@g.us", limit=10)
        self.assertLess(text.index("Tie Z"), text.index("Tie A"))
        self.assertLess(text.index("Tie A"), text.index("Early"))

    def test_sub_millisecond_timestamps_are_not_text_sorted(self):
        self.chat("micro@g.us", "Micro", "2025-01-01 00:00:00")
        self.message("micro-old", "micro@g.us", "1", "Micro old", "2025-01-01T00:00:00.123456700+00:00")
        self.message("micro-new", "micro@g.us", "1", "Micro new", "2025-01-01T00:00:00.123456800+00:00")

        text = self.list_text(chat_jid="micro@g.us")
        self.assertLess(text.index("Micro new"), text.index("Micro old"))
        text = self.list_text(chat_jid="micro@g.us", after="2025-01-01T00:00:00.123456750+00:00")
        self.assertNotIn("Micro old", text)
        self.assertIn("Micro new", text)

    def test_page_boundaries_are_stable_for_equal_timestamps(self):
        self.chat("page@g.us", "Page", "2025-01-01 00:00:00")
        for message_id in ("m3", "m2", "m1", "m0"):
            self.message(message_id, "page@g.us", "1", f"Content {message_id}", "2025-01-01T00:00:00+00:00")

        first = self.list_text(chat_jid="page@g.us", limit=2, page=0)
        second = self.list_text(chat_jid="page@g.us", limit=2, page=1)
        self.assertIn("Content m3", first)
        self.assertIn("Content m2", first)
        self.assertNotIn("Content m1", first)
        self.assertIn("Content m1", second)
        self.assertIn("Content m0", second)


class ExtremeTimestampAndOffsetTests(StoreTestCase):
    def test_python_utc_boundaries_round_trip(self):
        self.chat("boundary@g.us", "Boundary", "9999-12-31T23:59:59Z")
        self.message(
            "lower", "boundary@g.us", "1", "Boundary low", "1970-01-01T00:00:01Z"
        )
        self.message(
            "upper", "boundary@g.us", "1", "Boundary high", "9999-12-31T23:59:59Z"
        )

        text = self.list_text(chat_jid="boundary@g.us", limit=10)
        self.assertIn("[1970-01-01 00:00:01Z]", text)
        self.assertIn("[9999-12-31 23:59:59Z]", text)

        bounded = self.list_text(
            chat_jid="boundary@g.us",
            after="1970-01-01T00:00:00Z",
            before="9999-12-31T23:59:59.999999999Z",
            limit=10,
        )
        self.assertIn("Boundary low", bounded)
        self.assertIn("Boundary high", bounded)


    def test_year_bounds_and_extreme_timestamps_do_not_overflow(self):
        self.chat("extreme@g.us", "Extreme", "9999-12-31T23:59:59.999999999Z")
        self.message(
            "ancient",
            "extreme@g.us",
            "1",
            "Ancient",
            "0001-01-01T00:00:00.000000001Z",
        )
        self.message(
            "modern",
            "extreme@g.us",
            "1",
            "Modern",
            "2025-01-01T00:00:00Z",
        )
        self.message(
            "future",
            "extreme@g.us",
            "1",
            "Future",
            "9999-12-31T23:59:59.999999999Z",
        )

        text = self.list_text(chat_jid="extreme@g.us", limit=10)
        self.assertLess(text.index("Future"), text.index("Modern"))
        self.assertLess(text.index("Modern"), text.index("Ancient"))

        text = self.list_text(chat_jid="extreme@g.us", after="0001-01-01", limit=10)
        self.assertIn("Future", text)
        self.assertIn("Modern", text)
        self.assertIn("Ancient", text)

        text = self.list_text(
            chat_jid="extreme@g.us",
            after="0001-01-01T00:00:00.000000002Z",
            limit=10,
        )
        self.assertNotIn("Ancient", text)
        self.assertIn("Modern", text)
        self.assertIn("Future", text)

        text = self.list_text(
            chat_jid="extreme@g.us",
            before="9999-12-31T23:59:59.999999999Z",
            limit=10,
        )
        self.assertIn("Ancient", text)
        self.assertIn("Modern", text)
        self.assertNotIn("Future", text)

    def test_offset_fraction_orders_by_utc_instant(self):
        self.chat("fraction@g.us", "Fraction", "2024-12-31T22:30:00Z")
        self.message(
            "offset",
            "fraction@g.us",
            "1",
            "Fraction offset",
            "2025-01-01T00:30:00.123456789+02:00",
        )
        self.message(
            "utc-before",
            "fraction@g.us",
            "1",
            "Fraction before",
            "2024-12-31T22:30:00.123456788Z",
        )
        self.message(
            "utc-after",
            "fraction@g.us",
            "1",
            "Fraction after",
            "2024-12-31T22:30:00.123456790Z",
        )

        text = self.list_text(chat_jid="fraction@g.us", limit=10)
        self.assertLess(text.index("Fraction after"), text.index("Fraction offset"))
        self.assertLess(text.index("Fraction offset"), text.index("Fraction before"))

        for bound in (
            "2024-12-31T22:30:00.123456789Z",
            "2025-W01-2T223000.123456789Z",
            "20250101.003000,123456789+0200",
            "2024-12-31T22:30:00.1234567890Z",
        ):
            with self.subTest(bound=bound):
                after = self.list_text(chat_jid="fraction@g.us", after=bound)
                before = self.list_text(chat_jid="fraction@g.us", before=bound)
                self.assertIn("Fraction after", after)
                self.assertNotIn("Fraction offset", after)
                self.assertNotIn("Fraction before", after)
                self.assertIn("Fraction before", before)
                self.assertNotIn("Fraction offset", before)
                self.assertNotIn("Fraction after", before)

    def test_invalid_dates_do_not_echo_raw_input(self):
        for bound in (
            "not-a-date-7f3a",
            "2025-01-01T00:00:00+05:30.5",
            "2025-01-01T00:00:00.0000000001Z",
            "2025-01-01.12345678",
            "20250101,123456000000001Z",
            "2025-W01-3T1234560000000001+0200",
            "0001-01-01T00:00:00+01:00",
        ):
            with self.subTest(bound=bound):
                with self.assertRaises(ValueError) as raised:
                    self.list_text(after=bound)
                message = str(raised.exception)
                self.assertIn("after", message)
                self.assertNotIn(bound, message)


class ConnectionReuseTests(StoreTestCase):
    def test_retrieval_opens_one_connection_per_operation(self):
        self.chat("reuse@g.us", "Reuse", "2025-01-01 00:00:00")
        self.message("reuse-1", "reuse@g.us", "1@s.whatsapp.net", "First", "2025-01-01 00:00:00")
        self.message("reuse-2", "reuse@g.us", "1@s.whatsapp.net", "Second", "2025-01-01 00:01:00")

        original = whatsapp.open_message_db
        calls = []

        def counting_open():
            calls.append(1)
            return original()

        with self.store_env(), patch.object(
            whatsapp, "open_message_db", side_effect=counting_open
        ):
            whatsapp.list_messages(chat_jid="reuse@g.us", limit=2)
            self.assertEqual(len(calls), 1)
            whatsapp.list_chats()
            self.assertEqual(len(calls), 2)
            whatsapp.get_last_interaction("1@s.whatsapp.net")
            self.assertEqual(len(calls), 3)


class LatestRowTests(StoreTestCase):
    def test_latest_fields_use_the_actual_latest_row(self):
        self.chat("latest@g.us", "Latest", "2025-01-01 00:00:00")
        self.message("old", "latest@g.us", "7", "Old text", "2025-01-01T00:00:00+00:00")
        self.message("new", "latest@g.us", "8", "New text", "2025-01-02T00:00:00+00:00")

        with self.store_env():
            chats = whatsapp.list_chats(limit=10)
            chat = whatsapp.get_chat("latest@g.us")
        self.assertEqual(len(chats), 1)
        assert chat is not None
        self.assertEqual(chats[0].last_message, "New text")
        self.assertEqual(chats[0].last_sender, "8")
        self.assertEqual(chats[0].last_message_time, datetime.fromisoformat("2025-01-02T00:00:00+00:00"))
        self.assertEqual(chat.last_message, "New text")
        self.assertEqual(chat.last_message_time, datetime.fromisoformat("2025-01-02T00:00:00+00:00"))

    def test_equal_timestamps_use_the_id_tie_break(self):
        self.chat("tied@g.us", "Tied", "2025-01-01 00:00:00")
        self.message("a-old", "tied@g.us", "1", "Tie old", "2025-01-01T00:00:00+00:00")
        self.message("z-new", "tied@g.us", "1", "Tie new", "2025-01-01T00:00:00+00:00")

        with self.store_env():
            chat = whatsapp.get_chat("tied@g.us")
        assert chat is not None
        self.assertEqual(chat.last_message, "Tie new")

    def test_chat_order_has_a_deterministic_tie_break(self):
        self.chat("b@g.us", "B", "2025-01-01 00:00:00")
        self.chat("a@g.us", "A", "2025-01-01 00:00:00")

        with self.store_env():
            chats = whatsapp.list_chats(limit=10)
        self.assertEqual([chat.jid for chat in chats], ["a@g.us", "b@g.us"])

    def test_contact_chats_are_deduplicated(self):
        self.chat("group-one@g.us", "Group one", "2025-01-01 05:00:00")
        self.chat("group-two@g.us", "Group two", "2025-01-02 05:00:00")
        self.message("g1-a", "group-one@g.us", "222@s.whatsapp.net", "First", "2025-01-01 05:00:00")
        self.message("g1-b", "group-one@g.us", "222@s.whatsapp.net", "Second", "2025-01-01 04:00:00")
        self.message("g2-a", "group-two@g.us", "222@s.whatsapp.net", "Third", "2025-01-02 05:00:00")

        with self.store_env():
            chats = whatsapp.get_contact_chats("222")
        self.assertEqual([chat.jid for chat in chats], ["group-two@g.us", "group-one@g.us"])
        self.assertEqual([chat.last_message for chat in chats], ["Third", "First"])


class IdentityTests(StoreTestCase):
    def setUp(self):
        super().setUp()
        self.chat("1222@s.whatsapp.net", "Substring Trap", "2025-01-01 00:30:00")
        self.chat("222@s.whatsapp.net", "Direct Contact", "2025-01-01 03:00:00")
        self.chat("333@lid", "Direct LID", "2025-01-01 02:30:00")
        self.chat("222@lid", "Wrong LID", "2025-01-01 01:00:00")
        self.chat("group-full@g.us", "Group Full", "2025-01-01 05:00:00")
        self.chat("group-bare@g.us", "Group Bare", "2025-01-01 06:00:00")
        self.chat("group-lid@g.us", "Group LID", "2025-01-01 04:00:00")
        self.chat("group-lid-bare@g.us", "Group LID Bare", "2025-01-01 07:00:00")

        self.message("d-in", "222@s.whatsapp.net", "222", "Direct bare inbound", "2025-01-01 02:00:00")
        self.message("d-out", "222@s.whatsapp.net", "111", "Direct outbound", "2025-01-01 03:00:00", 1)
        self.message("lid-in", "333@lid", "333", "LID bare inbound", "2025-01-01 02:30:00")
        self.message("wrong-lid", "222@lid", "222", "LID numeric cross", "2025-01-01 01:00:00")
        self.message("g-full", "group-full@g.us", "222@s.whatsapp.net", "Group full PN", "2025-01-01 05:00:00")
        self.message("g-bare", "group-bare@g.us", "222", "Group bare", "2025-01-01 06:00:00")
        self.message("g-lid", "group-lid@g.us", "333@lid", "Group LID", "2025-01-01 04:00:00")
        self.message("g-lid-bare", "group-lid-bare@g.us", "333", "Group LID bare", "2025-01-01 07:00:00")

    def test_pn_contact_chats_ignore_ambiguous_group_bare_senders(self):
        with self.store_env():
            chats = whatsapp.get_contact_chats("222")
        jids = [chat.jid for chat in chats]
        self.assertEqual(jids, ["group-full@g.us", "222@s.whatsapp.net"])
        self.assertNotIn("group-bare@g.us", jids)
        self.assertNotIn("222@lid", jids)

    def test_full_pn_contact_chats_have_the_same_scope(self):
        with self.store_env():
            chats = whatsapp.get_contact_chats("222@s.whatsapp.net")
        self.assertEqual([chat.jid for chat in chats], ["group-full@g.us", "222@s.whatsapp.net"])

    def test_lid_contact_chats_only_use_qualified_lid_senders(self):
        with self.store_env():
            chats = whatsapp.get_contact_chats("333@lid")
        jids = [chat.jid for chat in chats]
        self.assertEqual(jids, ["group-lid@g.us", "333@lid"])
        self.assertNotIn("group-lid-bare@g.us", jids)
        self.assertNotIn("222@s.whatsapp.net", jids)

    def test_last_interaction_ignores_ambiguous_group_bare_sender(self):
        with self.store_env():
            text = whatsapp.get_last_interaction("222")
        assert text is not None
        self.assertIn("Group full PN", text)
        self.assertNotIn("Group bare", text)

    def test_sender_filter_recovers_only_direct_incoming_bare_pn(self):
        with self.store_env():
            text = whatsapp.list_messages(sender_phone_number="222", include_context=False, limit=50)
        self.assertIn("Direct bare inbound", text)
        self.assertIn("Group full PN", text)
        self.assertNotIn("Group bare", text)
        self.assertNotIn("LID bare inbound", text)
        self.assertNotIn("LID numeric cross", text)

        with self.store_env():
            full_text = whatsapp.list_messages(
                sender_phone_number="222@s.whatsapp.net", include_context=False, limit=50
            )
        self.assertIn("Direct bare inbound", full_text)
        self.assertIn("Group full PN", full_text)

    def test_bare_group_sender_remains_visible_but_unresolved(self):
        with self.store_env():
            group_text = whatsapp.list_messages(
                chat_jid="group-bare@g.us", include_context=False
            )
            direct_text = whatsapp.list_messages(
                chat_jid="222@s.whatsapp.net", include_context=False
            )
            lid_text = whatsapp.list_messages(chat_jid="333@lid", include_context=False)
        self.assertIn("From: 222: Group bare", group_text)
        self.assertNotIn("Direct Contact", group_text)
        self.assertIn("From: Direct Contact: Direct bare inbound", direct_text)
        self.assertIn("From: 333: LID bare inbound", lid_text)
        self.assertNotIn("From: Direct LID", lid_text)

    def test_lid_contacts_never_expose_a_numeric_phone_number(self):
        with self.store_env():
            contacts = whatsapp.search_contacts("Direct LID")
        self.assertEqual(len(contacts), 1)
        self.assertEqual(contacts[0].phone_number, "")
        self.assertEqual(contacts[0].jid, "333@lid")

    def test_direct_lookup_is_exact_and_lid_aware(self):
        with self.store_env():
            bare = whatsapp.get_direct_chat_by_contact("222")
            full = whatsapp.get_direct_chat_by_contact("222@s.whatsapp.net")
            lid = whatsapp.get_direct_chat_by_contact("333@lid")
            invalid = whatsapp.get_direct_chat_by_contact("222@example.com")
        assert bare is not None and full is not None and lid is not None
        self.assertEqual(bare.jid, "222@s.whatsapp.net")
        self.assertEqual(full.jid, "222@s.whatsapp.net")
        self.assertEqual(lid.jid, "333@lid")
        self.assertIsNone(invalid)

    def test_explicit_lid_interaction_does_not_guess_bare_senders(self):
        with self.store_env():
            text = whatsapp.get_last_interaction("333@lid")
            filtered = whatsapp.list_messages(
                sender_phone_number="333@lid", include_context=False, limit=50
            )
        assert text is not None
        self.assertIn("Group LID", text)
        self.assertNotIn("LID bare inbound", text)
        self.assertIn("Group LID", filtered)
        self.assertNotIn("LID bare inbound", filtered)
        self.assertNotIn("Group LID bare", filtered)


class ContextTests(StoreTestCase):
    def test_selected_null_id_row_skips_context_without_crashing(self):
        self.chat("legacy-target@g.us", "Legacy Target", "2025-02-01 00:00:02")
        self.message(None, "legacy-target@g.us", "1", "Legacy NULL target", "2025-02-01T00:00:02+00:00")
        self.message("older", "legacy-target@g.us", "1", "Older neighbor", "2025-02-01T00:00:01+00:00")

        original = whatsapp._load_message_context
        with patch.object(whatsapp, "_load_message_context", wraps=original) as loader, self.store_env():
            text = whatsapp.list_messages(
                chat_jid="legacy-target@g.us",
                limit=2,
                include_context=True,
                context_before=1,
                context_after=1,
            )

        self.assertIn("Legacy NULL target", text)
        self.assertIn("Older neighbor", text)
        self.assertTrue(all(call.args[1] is not None for call in loader.call_args_list))


    def setUp(self):
        super().setUp()
        self.chat("context-a@g.us", "Context A", "2025-01-01 00:00:00")
        self.chat("context-b@g.us", "Context B", "2025-01-01 00:00:00")
        timestamp = "2025-01-01T00:00:00+00:00"
        self.message("a-older", "context-a@g.us", "1", "A older", "2024-12-31T23:59:59+00:00")
        self.message("a-before", "context-a@g.us", "1", "A same-time before", timestamp)
        self.message("dup", "context-a@g.us", "1", "A target", timestamp)
        self.message("z-after", "context-a@g.us", "1", "A same-time after", timestamp)
        self.message("a-newer", "context-a@g.us", "1", "A newer", "2025-01-01T00:00:01+00:00")
        self.message("dup", "context-b@g.us", "2", "B duplicate target", timestamp)
        self.message("b-only", "context-b@g.us", "2", "B only", "2025-01-01T00:00:01+00:00")

    def test_duplicate_ids_require_an_explicit_chat(self):
        context = self.get_context("dup", chat_jid="context-a@g.us")
        with self.store_env(), self.assertRaises(ValueError):
            whatsapp.get_message_context("dup")

        self.assertEqual(context.message.content, "A target")
        self.assertNotIn("B duplicate target", [message.content for message in context.before + context.after])

    def test_context_tie_breaks_at_the_boundaries(self):
        context = self.get_context(
            "dup", before=5, after=5, chat_jid="context-a@g.us"
        )
        self.assertEqual(
            [message.content for message in context.before],
            ["A same-time before", "A older"],
        )
        self.assertEqual(
            [message.content for message in context.after],
            ["A same-time after", "A newer"],
        )

    def test_list_context_never_injects_another_chat(self):
        with self.store_env():
            text = whatsapp.list_messages(
                chat_jid="context-a@g.us",
                limit=1,
                include_context=True,
                context_before=5,
                context_after=5,
            )
        self.assertIn("A target", text)
        self.assertNotIn("B duplicate target", text)
        self.assertNotIn("B only", text)

    def test_unknown_message_and_chat_fail_cleanly(self):
        with self.assertRaises(ValueError):
            self.get_context("missing", chat_jid="context-a@g.us")
        with self.assertRaises(ValueError):
            self.get_context("dup", chat_jid="missing@g.us")


class OptionalLatestTests(StoreTestCase):
    def test_omitting_latest_fields_preserves_none(self):
        self.chat("empty@g.us", "Empty", None)
        with self.store_env():
            chat = whatsapp.get_chat("empty@g.us", include_last_message=False)
            chats = whatsapp.list_chats(include_last_message=False)
        assert chat is not None
        self.assertIsNone(chat.last_message)
        self.assertIsNone(chat.last_sender)
        self.assertIsNone(chat.last_is_from_me)
        self.assertIsNone(chats[0].last_message)


class MessageTypeFilterTests(StoreTestCase):
    def setUp(self):
        super().setUp()
        self.chat("types@g.us", "Types", "2025-01-01 00:00:00")

    def test_text_includes_legacy_rows_and_excludes_media(self):
        self.message("text-null", "types@g.us", "1", "Legacy text", "2025-01-01T00:00:01+00:00")
        self.message("text-empty", "types@g.us", "1", "Empty media text", "2025-01-01T00:00:02+00:00", media_type="")
        self.message("image", "types@g.us", "1", "Image body", "2025-01-01T00:00:03+00:00", media_type="image")

        text = self.list_text(message_type="text")
        self.assertIn("Legacy text", text)
        self.assertIn("Empty media text", text)
        self.assertNotIn("Image body", text)

    def test_each_media_type_is_exact(self):
        for media_type in ("image", "video", "audio", "document"):
            self.message(
                media_type,
                "types@g.us",
                "1",
                f"Body {media_type}",
                "2025-01-01T00:00:00+00:00",
                media_type=media_type,
            )

        for media_type in ("image", "video", "audio", "document"):
            text = self.list_text(message_type=media_type, limit=50)
            self.assertIn(f"Body {media_type}", text)
            for other in {"image", "video", "audio", "document"} - {media_type}:
                self.assertNotIn(f"Body {other}", text)

    def test_type_filter_preserves_date_and_pagination_order(self):
        self.message("image-old", "types@g.us", "1", "Old image", "2025-01-01T00:00:01+00:00", media_type="image")
        self.message("text-middle", "types@g.us", "1", "Middle text", "2025-01-01T00:00:02+00:00")
        self.message("image-new", "types@g.us", "1", "New image", "2025-01-01T00:00:03+00:00", media_type="image")

        page = self.list_text(message_type="image", limit=1, page=1)
        self.assertIn("Old image", page)
        self.assertNotIn("New image", page)
        self.assertNotIn("Middle text", page)

        filtered = self.list_text(
            message_type="image", after="2025-01-01T00:00:02+00:00", limit=50
        )
        self.assertIn("New image", filtered)
        self.assertNotIn("Old image", filtered)

    def test_unknown_type_is_rejected_without_echoing_input(self):
        with self.assertRaisesRegex(ValueError, "^message_type must be"):
            self.list_text(message_type="image' OR 1=1")

    def test_unknown_type_is_rejected_before_db_access(self):
        with (
            patch.object(whatsapp, "open_message_db") as opened,
            self.assertRaisesRegex(ValueError, "^message_type must be"),
        ):
            whatsapp.list_messages(message_type="animation")
        self.assertFalse(opened.called)


class NameBatchingTests(StoreTestCase):
    def setUp(self):
        super().setUp()
        self.chat("222@s.whatsapp.net", "Direct Contact", "2025-01-01 00:00:00")
        self.chat("group@g.us", "Group", "2025-01-01 00:00:00")
        self.chat("333@lid", "Direct LID", "2025-01-01 00:00:00")
        self.chat("empty@s.whatsapp.net", "", "2025-01-01 00:00:00")
        self.message("m1", "222@s.whatsapp.net", "222", "direct bare", "2025-01-01T00:00:01+00:00")
        self.message("m2", "group@g.us", "222", "group bare", "2025-01-01T00:00:02+00:00")
        self.message("m3", "group@g.us", "222@s.whatsapp.net", "group full", "2025-01-01T00:00:03+00:00")
        self.message("m4", "333@lid", "333", "lid bare", "2025-01-01T00:00:04+00:00")
        self.message("m5", "group@g.us", "333@lid", "lid full", "2025-01-01T00:00:05+00:00")
        self.message("m6", "222@s.whatsapp.net", "111", "out", "2025-01-01T00:00:06+00:00", 1)
        self.message("m7", "group@g.us", "999@s.whatsapp.net", "unknown", "2025-01-01T00:00:07+00:00")
        self.message("m8", "empty@s.whatsapp.net", "444", "empty name", "2025-01-01T00:00:08+00:00")

    def test_name_batching_does_not_read_json1_virtual_table(self):
        def deny_json1_reads(action, table, _column, _database, _trigger):
            if action == sqlite3.SQLITE_READ and table == "json_each":
                return sqlite3.SQLITE_DENY
            return sqlite3.SQLITE_OK

        original = whatsapp.open_message_db

        def opened_without_json1():
            conn = original()
            conn.set_authorizer(deny_json1_reads)
            return conn

        with patch.object(
            whatsapp, "open_message_db", side_effect=opened_without_json1
        ):
            text = self.list_text(limit=20)

        self.assertIn("Chat: Group From: Direct Contact: group full", text)

    def test_name_batching_splits_at_500_bound_values(self):
        chats = []
        messages = []
        for target_index in range(50):
            target_jid = f"bulk{target_index:02d}@g.us"
            chats.append((target_jid, f"Bulk {target_index}", "2025-02-01T00:00:00+00:00"))
            for position in range(11):
                sender_index = target_index * 11 + position
                sender_jid = f"8{sender_index:04d}@s.whatsapp.net"
                chats.append((sender_jid, f"Bulk Sender {sender_index}", "2025-02-01T00:00:00+00:00"))
                is_target = position == 5
                messages.append(
                    (
                        f"bulk-{target_index}-{position}",
                        target_jid,
                        sender_jid,
                        f"bulk {target_index}-{position}",
                        f"2025-02-01T00:00:{position:02d}+00:00",
                        0,
                        None if is_target else "image",
                    )
                )
        with closing(sqlite3.connect(self.db_path)) as db, db:
            db.executemany(
                "INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
                chats,
            )
            db.executemany(
                "INSERT INTO messages "
                "(id, chat_jid, sender, content, timestamp, is_from_me, media_type) "
                "VALUES (?, ?, ?, ?, ?, ?, ?)",
                messages,
            )

        queries: list[str] = []
        original = whatsapp.open_message_db

        def traced_open():
            conn = original()
            conn.set_trace_callback(queries.append)
            return conn

        with patch.object(whatsapp, "open_message_db", side_effect=traced_open), self.store_env():
            text = whatsapp.list_messages(
                message_type="text",
                limit=50,
                include_context=True,
                context_before=5,
                context_after=5,
            )

        name_reads = [
            q for q in queries if " FROM chats" in q and "JOIN chats" not in q
        ]
        self.assertEqual(len(name_reads), 2)
        self.assertTrue(all("json_each" not in q for q in name_reads))
        self.assertIn(
            "Chat: Bulk 0 From: Bulk Sender 0: "
            "[image - Message ID: bulk-0-0 - Chat JID: bulk00@g.us] bulk 0-0",
            text,
        )
        self.assertIn(
            "Chat: Bulk 49 From: Bulk Sender 549: "
            "[image - Message ID: bulk-49-10 - Chat JID: bulk49@g.us] bulk 49-10",
            text,
        )

    def test_list_messages_batches_sender_name_reads(self):
        queries: list[str] = []
        original = whatsapp.open_message_db

        def traced_open():
            conn = original()
            conn.set_trace_callback(queries.append)
            return conn

        with patch.object(whatsapp, "open_message_db", side_effect=traced_open), self.store_env():
            whatsapp.list_messages(include_context=False, limit=20)

        selects = [q for q in queries if q.lstrip().upper().startswith("SELECT")]
        name_reads = [q for q in selects if " FROM chats" in q and "JOIN chats" not in q]
        self.assertEqual(len(name_reads), 1, selects)
        self.assertEqual(len(selects), 2, selects)

    def test_batched_names_preserve_identity_and_fallbacks(self):
        text = self.list_text(limit=20)
        self.assertIn("Chat: Direct Contact From: Direct Contact: direct bare", text)
        self.assertIn("Chat: Group From: 222: group bare", text)
        self.assertIn("Chat: Group From: Direct Contact: group full", text)
        self.assertIn("Chat: Direct LID From: 333: lid bare", text)
        self.assertIn("Chat: Group From: Direct LID: lid full", text)
        self.assertIn("Chat: Direct Contact From: Me: out", text)
        self.assertIn("Chat: Group From: 999@s.whatsapp.net: unknown", text)
        self.assertIn("From: 444: empty name", text)


class LikePatternEscapingTests(StoreTestCase):
    """User search text matches literally; LIKE metacharacters are data."""

    def setUp(self):
        super().setUp()
        self.chat("like@g.us", "Like Test", "2025-01-01T00:00:00Z")
        self.message("pct", "like@g.us", "1", "100% done", "2025-01-01T00:00:01Z")
        self.message("plain", "like@g.us", "1", "100 done", "2025-01-01T00:00:02Z")
        self.message(
            "underscore", "like@g.us", "1", "a_c literal", "2025-01-01T00:00:03Z"
        )
        self.message("xchar", "like@g.us", "1", "axc literal", "2025-01-01T00:00:04Z")
        self.message(
            "backslash", "like@g.us", "1", r"path\seg", "2025-01-01T00:00:05Z"
        )
        self.message(
            "nobackslash", "like@g.us", "1", "pathseg", "2025-01-01T00:00:06Z"
        )
        self.chat("ann_100@s.whatsapp.net", "Ann_100%", "2025-01-01T00:00:00Z")
        self.chat("annx100@s.whatsapp.net", "AnnX100Y", "2025-01-01T00:00:00Z")

    def test_message_query_treats_percent_literally(self):
        text = self.list_text(chat_jid="like@g.us", query="100%", limit=10)
        self.assertIn("100% done", text)
        self.assertNotIn("100 done", text)

    def test_message_query_treats_underscore_literally(self):
        text = self.list_text(chat_jid="like@g.us", query="a_c", limit=10)
        self.assertIn("a_c literal", text)
        self.assertNotIn("axc literal", text)

    def test_message_query_treats_backslash_literally(self):
        text = self.list_text(chat_jid="like@g.us", query="path\\seg", limit=10)
        self.assertIn("path\\seg", text)
        self.assertNotIn("pathseg", text)

    def test_bare_wildcard_query_returns_only_literal_matches(self):
        text = self.list_text(chat_jid="like@g.us", query="%", limit=10)
        self.assertIn("100% done", text)
        for decoy in ("100 done", "a_c literal", "axc literal", "pathseg"):
            self.assertNotIn(decoy, text)
        self.assertEqual(text.count("Chat: Like Test"), 1, text)

    def test_chat_query_treats_wildcards_literally(self):
        with self.store_env():
            underscore = whatsapp.list_chats(query="ann_100", limit=20)
            percent = whatsapp.list_chats(query="Ann_100%", limit=20)
            wildcard = whatsapp.list_chats(query="%", limit=20)

        self.assertEqual([chat.jid for chat in underscore], ["ann_100@s.whatsapp.net"])
        self.assertEqual([chat.jid for chat in percent], ["ann_100@s.whatsapp.net"])
        self.assertEqual([chat.jid for chat in wildcard], ["ann_100@s.whatsapp.net"])

    def test_contact_search_treats_wildcards_literally(self):
        with self.store_env():
            underscore = whatsapp.search_contacts("ann_100")
            percent = whatsapp.search_contacts("%")

        self.assertEqual([contact.jid for contact in underscore], ["ann_100@s.whatsapp.net"])
        self.assertEqual([contact.jid for contact in percent], ["ann_100@s.whatsapp.net"])


class MalformedStoredTimestampTests(StoreTestCase):
    """Malformed stored timestamps fail closed without leaking raw values."""

    BAD_TIMESTAMPS = (
        None,
        "not-a-date-secret",
        20260101,
        "0001-01-01T00:00:00+02:00",
    )

    def setUp(self):
        super().setUp()
        for index, value in enumerate(self.BAD_TIMESTAMPS):
            jid = self.jid(index)
            self.chat(jid, f"Bad {index}", value)
            self.message(f"bad-{index}", jid, "1", "Bad row", value)

    @staticmethod
    def jid(index: int) -> str:
        return f"1555000{index}@s.whatsapp.net"

    def test_context_reports_bad_target_timestamp_without_echoing_it(self):
        for index, value in enumerate(self.BAD_TIMESTAMPS):
            with self.subTest(value=value):
                with self.store_env(), self.assertRaises(ValueError) as raised:
                    whatsapp.get_message_context(f"bad-{index}")
                message = str(raised.exception)
                self.assertIn("has an invalid timestamp", message)
                self.assertNotIn("not-a-date-secret", message)

    def test_message_reads_fail_closed_on_bad_rows(self):
        for index, value in enumerate(self.BAD_TIMESTAMPS):
            with self.subTest(value=value):
                with self.store_env(), self.assertRaises(
                    whatsapp.MessageStoreError
                ) as raised:
                    whatsapp.list_messages(
                        chat_jid=self.jid(index), include_context=False
                    )
                self.assertNotIn("not-a-date-secret", str(raised.exception))
                with self.store_env(), self.assertRaises(whatsapp.MessageStoreError):
                    whatsapp.get_last_interaction(self.jid(index))

    def test_chat_reads_tolerate_bad_summary_timestamps(self):
        adapter: TypeAdapter[Any] = TypeAdapter(whatsapp.Chat)
        for index, value in enumerate(self.BAD_TIMESTAMPS):
            with self.subTest(value=value):
                jid = self.jid(index)
                contact = f"1555000{index}"
                with self.store_env():
                    chats = whatsapp.list_chats(limit=20)
                    chat = whatsapp.get_chat(jid)
                    direct = whatsapp.get_direct_chat_by_contact(contact)
                    contact_chats = whatsapp.get_contact_chats(contact)

                listed = {item.jid: item for item in chats}[jid]
                self.assertIsNone(listed.last_message_time)
                assert chat is not None
                self.assertIsNone(chat.last_message_time)
                assert direct is not None
                self.assertIsNone(direct.last_message_time)
                self.assertIn(jid, [item.jid for item in contact_chats])
                for payload in (listed, chat, direct):
                    encoded = adapter.dump_json(payload).decode()
                    self.assertNotIn("not-a-date-secret", encoded)


class UtcTimestampAndMessageIdTests(StoreTestCase):
    """Display must agree with the instant the filters already compare."""

    def setUp(self):
        super().setUp()
        self.chat("100@s.whatsapp.net", "Direct Contact", "2026-12-14 17:22:40")
        self.message("msg-local", "100@s.whatsapp.net", "100", "offset hello", "2026-12-15 01:22:40+08:00", is_from_me=1)

    def test_local_offset_timestamp_renders_as_utc(self):
        text = self.list_text(chat_jid="100@s.whatsapp.net")
        self.assertIn("[2026-12-14 17:22:40Z]", text)
        self.assertNotIn("01:22:40", text)
        with self.store_env():
            last = whatsapp.get_last_interaction("100@s.whatsapp.net")
        assert last is not None
        self.assertIn("[2026-12-14 17:22:40Z]", last)

    def test_formatted_utc_round_trips_through_bounds(self):
        inside = self.list_text(
            chat_jid="100@s.whatsapp.net",
            after="2026-12-14 17:22:39Z",
            before="2026-12-14 17:22:41Z",
        )
        self.assertIn("offset hello", inside)
        self.assertEqual(
            self.list_text(
                chat_jid="100@s.whatsapp.net", after="2026-12-14 17:22:40Z"
            ),
            "No messages to display.",
            "an after bound at the displayed instant is not strictly after",
        )
        self.assertEqual(
            self.list_text(
                chat_jid="100@s.whatsapp.net", before="2026-12-14 17:22:40Z"
            ),
            "No messages to display.",
            "a before bound at the displayed instant is not strictly before",
        )

    def test_non_media_message_exposes_message_id(self):
        text = self.list_text(chat_jid="100@s.whatsapp.net")
        self.assertIn("[2026-12-14 17:22:40Z] [id: msg-local] Chat: Direct Contact From: Me: offset hello", text)
        self.assertIn("From: Me: offset hello", text)

    def test_media_message_keeps_media_prefix_alongside_id(self):
        self.message("msg-media", "100@s.whatsapp.net", "100", "image body", "2026-12-15 01:22:41+08:00", is_from_me=1, media_type="image")
        text = self.list_text(chat_jid="100@s.whatsapp.net", message_type="image")
        self.assertIn("[2026-12-14 17:22:41Z] [id: msg-media]", text)
        self.assertIn("[image - Message ID: msg-media - Chat JID: 100@s.whatsapp.net]", text)
        self.assertIn("From: Me: [image", text)

    def test_naive_timestamp_renders_with_utc_suffix(self):
        self.message("msg-naive", "100@s.whatsapp.net", "100", "legacy naive", "2025-01-02 03:04:05", is_from_me=1)
        text = self.list_text(chat_jid="100@s.whatsapp.net", query="legacy naive")
        self.assertIn("[2025-01-02 03:04:05Z] [id: msg-naive]", text)


class PublicWrapperValidationTests(unittest.TestCase):
    def test_numeric_arguments_fail_closed_before_opening_the_store(self):
        cases: tuple[tuple[Any, str, tuple[Any, ...]], ...] = (
            (whatsapp.list_messages, "limit", (0, 51)),
            (whatsapp.list_messages, "page", (-1, 1001)),
            (whatsapp.list_messages, "context_before", (-1, 6)),
            (whatsapp.list_messages, "context_after", (-1, 6)),
            (whatsapp.list_chats, "limit", (0, 51)),
            (whatsapp.list_chats, "page", (-1, 1001)),
            (whatsapp.get_contact_chats, "limit", (0, 51)),
            (whatsapp.get_contact_chats, "page", (-1, 1001)),
            (whatsapp.get_message_context, "before", (-1, 6)),
            (whatsapp.get_message_context, "after", (-1, 6)),
        )
        for func, field, values in cases:
            for value in values:
                with self.subTest(func=func.__name__, field=field, value=value):
                    kwargs: dict[str, Any] = {"jid": "222"} if func is whatsapp.get_contact_chats else (
                        {"message_id": "m1"} if func is whatsapp.get_message_context else {}
                    )
                    kwargs[field] = value
                    with (
                        patch.object(
                            whatsapp,
                            "open_message_db",
                            side_effect=AssertionError("opened store"),
                        ),
                        self.assertRaises(ValueError),
                    ):
                        cast(Any, func)(**kwargs)

    def test_non_integer_limits_fail_closed(self):
        for value in (True, 1.5, "20"):
            with self.subTest(value=value), self.assertRaises(ValueError):
                cast(Any, whatsapp.list_messages)(limit=value)

    def test_search_query_respects_the_wrapper_length_bound(self):
        with self.assertRaises(ValueError):
            whatsapp.search_contacts("x" * 513)


class PublicSearchQueryValidationTests(StoreTestCase):
    def setUp(self):
        super().setUp()
        self.chat("100@g.us", "Validation Chat", "2025-01-01 00:00:00")
        self.message("m1", "100@g.us", "1", "hello", "2025-01-01 00:00:00")

    def test_list_messages_validates_query_when_present(self):
        self.assertIsInstance(self.list_text(chat_jid="100@g.us", query="x" * 512), str)
        for query in ("x" * 513, 123):
            with self.subTest(query_type=type(query).__name__), self.assertRaises(ValueError):
                cast(Any, whatsapp.list_messages)(include_context=False, query=query)

    def test_list_chats_validates_query_when_present(self):
        with self.store_env():
            self.assertEqual(len(whatsapp.list_chats(query="x" * 512)), 0)
            for query in ("x" * 513, 123):
                with self.subTest(query_type=type(query).__name__), self.assertRaises(ValueError):
                    cast(Any, whatsapp.list_chats)(query=query)


if __name__ == "__main__":
    unittest.main()


class ReactionSendTests(unittest.TestCase):
    """Fail-closed validation and HTTP edge cases for whatsapp.send_reaction."""

    TOKEN = "0123456789abcdef" * 4
    CHAT = "100@g.us"
    EMOJI = "\U0001F44D"

    def setUp(self):
        self._env = patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.TOKEN,
                "WHATSAPP_MCP_ENABLE_REACTION_SEND": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": " 100@g.us , 100 ",
            },
        )
        self._env.start()
        self.addCleanup(self._env.stop)
        self._session_patch = patch("requests.Session", autospec=True)
        self.session = self._session_patch.start()
        self.addCleanup(self._session_patch.stop)
        self.client = self.session.return_value.__enter__.return_value
        self.client.post.return_value.status_code = 200
        self.client.post.return_value.json.return_value = {"success": True}

    def test_disabled_by_default_without_bridge_calls(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_REACTION_SEND": ""}):
            self.assertEqual(
                whatsapp.send_reaction(self.CHAT, "MSG1", self.EMOJI),
                (False, "Reactions are disabled"),
            )
        self.session.assert_not_called()

    def test_recipient_must_be_exact_and_well_formed(self):
        for chat in ("100", "100@s.whatsapp.net", "100@lid", "100@g.us ", " 100@g.us", "200@g.us", "100-1@g.us"):
            with self.subTest(chat=chat):
                self.assertEqual(
                    whatsapp.send_reaction(chat, "MSG1", self.EMOJI),
                    (False, "Recipient is not allowed"),
                )
        self.session.assert_not_called()

    def test_missing_token_fails_before_http(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": ""}):
            self.assertEqual(
                whatsapp.send_reaction(self.CHAT, "MSG1", self.EMOJI),
                (False, "Bridge credential is not configured"),
            )
        self.session.assert_not_called()

    def test_message_id_is_required_and_utf8_byte_bounded(self):
        for message_id in ("", "   ", "x" * 129, "é" * 65):
            with self.subTest(message_id=message_id[:8]):
                self.assertEqual(
                    whatsapp.send_reaction(self.CHAT, message_id, self.EMOJI),
                    (False, "Message id is required"),
                )
        self.session.assert_not_called()
        self.assertEqual(
            whatsapp.send_reaction(self.CHAT, "é" * 64, self.EMOJI),
            (True, "Reaction sent"),
        )

    def test_invalid_emoji_is_refused(self):
        for emoji in (
            "",
            "   ",
            "\x00",
            "\n",
            "a\x1fb",
            "a" * 65,
            "\U0001F44D" * 17,
            "\u202e\U0001F44D",
            "\u200b\U0001F44D",
            "\ue000",
            "\U000E0000\U0001F44D",
        ):
            with self.subTest(emoji=emoji[:8], length=len(emoji.encode())):
                self.assertEqual(
                    whatsapp.send_reaction(self.CHAT, "MSG1", emoji),
                    (False, "Invalid emoji"),
                )
        self.session.assert_not_called()

    def test_emoji_unicode_contract_accepts_zwj_skin_tone_and_tag_flags(self):
        for emoji in (
            "\U0001F44D",
            "\u2764\ufe0f\u200d\U0001F525",
            "\U0001F468\u200d\U0001F469\u200d\U0001F467",
            "\U0001F469\U0001F3FD\u200d\U0001F4BB",
            "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F",
        ):
            with self.subTest(emoji=emoji):
                self.assertEqual(
                    whatsapp.send_reaction(self.CHAT, "MSG1", emoji),
                    (True, "Reaction sent"),
                )

    def test_success_posts_exactly_once(self):
        self.assertEqual(
            whatsapp.send_reaction(self.CHAT, " MSG1 ", self.EMOJI),
            (True, "Reaction sent"),
        )
        self.client.post.assert_called_once_with(
            "http://127.0.0.1:8080/api/react",
            json={"chat_jid": self.CHAT, "message_id": "MSG1", "emoji": self.EMOJI},
            headers={"Authorization": f"Bearer {self.TOKEN}"},
            allow_redirects=False,
            timeout=(3, 32),
        )
        self.assertGreater(self.client.post.call_args.kwargs["timeout"][1], 25)
        self.assertIs(self.client.trust_env, False)

    def test_unconfirmed_success_is_not_reported_as_sent(self):
        self.client.post.return_value.json.return_value = {"success": False}
        self.assertEqual(
            whatsapp.send_reaction(self.CHAT, "MSG1", self.EMOJI),
            (False, "Bridge did not confirm the reaction; delivery may be unknown"),
        )

    def test_target_errors_are_distinct(self):
        for code, message, body in (
            (404, "Message target not found", "Message target not found\n"),
            (409, "Message target identity is not verified", "Message target identity is not verified\n"),
            (409, "Message target is not eligible", "Message target is not eligible\n"),
            (400, "Bridge rejected the reaction (HTTP 400)", "Invalid emoji\n"),
            (403, "Bridge rejected the reaction (HTTP 403)", "Reactions are disabled\n"),
            (502, "Bridge failed to confirm reaction (HTTP 502); delivery may be unknown", "Reaction failed\n"),
        ):
            with self.subTest(code=code, message=message):
                self.client.post.return_value.status_code = code
                self.client.post.return_value.text = body
                self.assertEqual(whatsapp.send_reaction(self.CHAT, "MSG1", self.EMOJI), (False, message))

    def test_request_failure_never_retries(self):
        import requests

        self.client.post.side_effect = requests.Timeout("fixture")
        self.assertEqual(
            whatsapp.send_reaction(self.CHAT, "MSG1", self.EMOJI),
            (False, "Bridge request failed; delivery may be unknown"),
        )
        assert self.client.post.call_count == 1


class GroupInfoTests(unittest.TestCase):
    """Strictly bounded, opt-in live group metadata retrieval."""

    TOKEN = "0123456789abcdef" * 4
    CHAT = "120363000000000001@g.us"
    GROUP: ClassVar[dict[str, object]] = {
        "jid": CHAT,
        "name": "Fixture group",
        "topic": "Fixture topic",
        "owner_jid": "100@s.whatsapp.net",
        "created_at": "2025-01-01T00:00:00Z",
        "participant_count": 2,
        "participants": [
            {"jid": "100@s.whatsapp.net", "is_admin": True, "is_super_admin": False},
            {"jid": "101@lid", "is_admin": False, "is_super_admin": True},
        ],
        "truncated": False,
    }

    def setUp(self):
        self._env = patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.TOKEN,
                "WHATSAPP_MCP_ENABLE_GROUP_INFO": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": f" {self.CHAT} , 100@g.us ",
            },
        )
        self._env.start()
        self.addCleanup(self._env.stop)
        self._session_patch = patch("requests.Session", autospec=True)
        self.session = self._session_patch.start()
        self.addCleanup(self._session_patch.stop)
        self.client = self.session.return_value.__enter__.return_value
        self.response = self.client.post.return_value
        self.response.status_code = 200
        self.response.iter_content.return_value = [
            b'{"success":true,"message":"Group info retrieved","group":' + json.dumps(self.GROUP).encode() + b"}"
        ]

    def test_disabled_by_default_without_bridge_calls(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_GROUP_INFO": ""}):
            self.assertEqual(
                whatsapp.get_group_info(self.CHAT),
                {"success": False, "message": "Group info is disabled"},
            )
        self.session.assert_not_called()

    def test_recipient_must_be_allowlisted_group_jid(self):
        for chat in ("100", "100@s.whatsapp.net", "100@lid", "200@g.us", f" {self.CHAT}"):
            with self.subTest(chat=chat):
                self.assertEqual(
                    whatsapp.get_group_info(chat),
                    {"success": False, "message": "Recipient is not allowed"},
                )
        self.session.assert_not_called()

    def test_missing_token_fails_before_http(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": ""}):
            self.assertEqual(
                whatsapp.get_group_info(self.CHAT),
                {"success": False, "message": "Bridge credential is not configured"},
            )
        self.session.assert_not_called()

    def test_success_is_bounded_and_closes_response(self):
        self.assertEqual(
            whatsapp.get_group_info(self.CHAT),
            {"success": True, "message": "Group info retrieved", "group": self.GROUP},
        )
        self.client.post.assert_called_once_with(
            "http://127.0.0.1:8080/api/group-info",
            json={"chat_jid": self.CHAT},
            headers={"Authorization": f"Bearer {self.TOKEN}"},
            allow_redirects=False,
            stream=True,
            timeout=(3, 20),
        )
        self.response.iter_content.assert_called_once_with(chunk_size=8192)
        self.response.close.assert_called_once_with()
        self.assertIs(self.client.trust_env, False)

    def test_response_size_and_chunk_types_are_bounded(self):
        for chunks in (
            [b"x" * (64 * 1024 + 1)],
            [b"x" * (64 * 1024), b"y"],
            ["not bytes"],
        ):
            with self.subTest(chunks=len(chunks)):
                self.response.iter_content.return_value = chunks
                self.assertEqual(
                    whatsapp.get_group_info(self.CHAT),
                    {"success": False, "message": "Invalid bridge response"},
                )
                self.response.close.assert_called()

    def test_disabled_and_allowlist_errors_pass_through(self):
        for code, body, message in (
            (403, {"success": False, "message": "Group info is disabled"}, "Group info is disabled"),
            (403, {"success": False, "message": "Recipient is not allowed"}, "Recipient is not allowed"),
            (403, {"success": False, "message": "other"}, "Bridge rejected group info (HTTP 403)"),
            (400, {"success": False, "message": "Invalid group JID"}, "Bridge rejected group info (HTTP 400)"),
            (502, {"success": False, "message": "failed"}, "Bridge failed to retrieve group info (HTTP 502)"),
        ):
            with self.subTest(code=code, body=body):
                self.response.status_code = code
                self.response.iter_content.return_value = [json.dumps(body).encode()]
                self.assertEqual(
                    whatsapp.get_group_info(self.CHAT),
                    {"success": False, "message": message},
                )

    def test_invalid_json_or_unconfirmed_success_is_rejected(self):
        for raw in (
            b"not json",
            b'{"success":false}',
            b'{"success":true}',
            b'{"success":true,"group":{}}',
            b'{"success":true,"group":"not an object"}',
        ):
            with self.subTest(raw=raw):
                self.response.iter_content.return_value = [raw]
                result = whatsapp.get_group_info(self.CHAT)
                self.assertFalse(result["success"])

    def test_malformed_group_payload_is_rejected(self):
        base = dict(self.GROUP)
        bad_groups = [
            {**base, "jid": "120363000000000099@g.us"},
            {**base, "name": 1},
            {**base, "participant_count": True},
            {**base, "participant_count": -1},
            {**base, "truncated": "false"},
            {**base, "participants": "nope"},
            {**base, "participants": [{"jid": "", "is_admin": False, "is_super_admin": False}]},
            {**base, "participants": [{"jid": "100", "is_admin": 1, "is_super_admin": False}]},
            {**base, "participants": [
                {"jid": f"{i}", "is_admin": False, "is_super_admin": False}
                for i in range(101)
            ]},
        ]
        for group in bad_groups:
            with self.subTest(keys=sorted(group)):
                self.response.iter_content.return_value = [
                    json.dumps({"success": True, "group": group}).encode()
                ]
                self.assertEqual(
                    whatsapp.get_group_info(self.CHAT),
                    {"success": False, "message": "Invalid bridge response"},
                )

    def test_request_failure_never_retries(self):
        import requests

        self.client.post.side_effect = requests.Timeout("fixture")
        self.assertEqual(
            whatsapp.get_group_info(self.CHAT),
            {"success": False, "message": "Bridge request failed"},
        )
        self.assertEqual(self.client.post.call_count, 1)


class ProfilePictureTests(unittest.TestCase):
    """Opt-in profile-picture metadata uses the R15 boundary pattern."""

    TOKEN = "0123456789abcdef" * 4
    CHAT = "100@g.us"
    OTHER = "200@s.whatsapp.net"
    FOUND: ClassVar[dict[str, Any]] = {
        "success": True,
        "message": "Profile picture retrieved",
        "jid": "100@g.us",
        "has_picture": True,
        "status": "available",
        "id": "picture-id",
        "type": "image",
        "direct_path": "/v/t62/photo",
    }

    def setUp(self):
        self._env = patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.TOKEN,
                "WHATSAPP_MCP_ENABLE_PROFILE_PICTURE": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": f" {self.CHAT} , {self.OTHER} ",
            },
        )
        self._env.start()
        self.addCleanup(self._env.stop)
        self._session_patch = patch("requests.Session", autospec=True)
        self.session = self._session_patch.start()
        self.addCleanup(self._session_patch.stop)
        self.client = self.session.return_value.__enter__.return_value
        self.response = self.client.post.return_value
        self.response.status_code = 200
        self.response.iter_content.return_value = [json.dumps(self.FOUND).encode()]

    def test_disabled_by_default_without_bridge_calls(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_PROFILE_PICTURE": ""}):
            self.assertEqual(
                whatsapp.get_profile_picture(self.CHAT),
                {"success": False, "message": "Profile picture is disabled"},
            )
        self.session.assert_not_called()

    def test_recipient_must_be_allowlisted_canonical_jid(self):
        for jid in ("100", "100@lid", "100@s.whatsapp.net", "200@g.us", f" {self.CHAT}"):
            with self.subTest(jid=jid):
                self.assertEqual(
                    whatsapp.get_profile_picture(jid),
                    {"success": False, "message": "Recipient is not allowed"},
                )
        self.session.assert_not_called()

    def test_missing_token_fails_before_http(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": ""}):
            self.assertEqual(
                whatsapp.get_profile_picture(self.CHAT),
                {"success": False, "message": "Bridge credential is not configured"},
            )
        self.session.assert_not_called()

    def test_success_is_bounded_and_closes_response(self):
        self.assertEqual(whatsapp.get_profile_picture(self.CHAT, preview=False), self.FOUND)
        self.client.post.assert_called_once_with(
            "http://127.0.0.1:8080/api/profile-picture",
            json={"jid": self.CHAT, "preview": False},
            headers={"Authorization": f"Bearer {self.TOKEN}"},
            allow_redirects=False,
            stream=True,
            timeout=(3, 20),
        )
        self.response.iter_content.assert_called_once_with(chunk_size=8192)
        self.response.close.assert_called_once_with()
        self.assertIs(self.client.trust_env, False)

    def test_status_results_and_omitted_metadata(self):
        for status, has_picture in (("not_set", False), ("unauthorized", False)):
            payload = {
                "success": True, "message": "status", "jid": self.CHAT,
                "has_picture": has_picture, "status": status,
            }
            self.response.iter_content.return_value = [json.dumps(payload).encode()]
            self.assertEqual(
                whatsapp.get_profile_picture(self.CHAT),
                {
                    "success": True, "message": "Profile picture retrieved",
                    "jid": self.CHAT, "has_picture": False, "status": status,
                },
            )

    def test_malformed_payload_is_rejected(self):
        for payload in (
            {"success": False},
            {**self.FOUND, "jid": self.OTHER},
            {**self.FOUND, "has_picture": "true"},
            {**self.FOUND, "status": "other"},
            {**self.FOUND, "has_picture": False},
            {**self.FOUND, "status": "not_set"},
            {**self.FOUND, "id": 1},
            {**self.FOUND, "direct_path": "/v/../secret"},
            {**self.FOUND, "direct_path": "https://evil.example/photo"},
        ):
            with self.subTest(payload=payload):
                self.response.iter_content.return_value = [json.dumps(payload).encode()]
                self.assertEqual(
                    whatsapp.get_profile_picture(self.CHAT),
                    {"success": False, "message": "Invalid bridge response"},
                )

    def test_response_size_and_chunk_types_are_bounded(self):
        for chunks in (
            [b"x" * (64 * 1024 + 1)],
            [b"x" * (64 * 1024), b"y"],
            ["not bytes"],
        ):
            with self.subTest(chunks=len(chunks)):
                self.response.iter_content.return_value = chunks
                self.assertEqual(
                    whatsapp.get_profile_picture(self.CHAT),
                    {"success": False, "message": "Invalid bridge response"},
                )
                self.response.close.assert_called()

    def test_disabled_allowlist_and_http_errors_map_safely(self):
        for code, body, message in (
            (403, {"success": False, "message": "Profile picture is disabled"}, "Profile picture is disabled"),
            (403, {"success": False, "message": "Recipient is not allowed"}, "Recipient is not allowed"),
            (403, {"success": False, "message": "other"}, "Bridge rejected profile picture (HTTP 403)"),
            (400, {"success": False, "message": "Invalid profile JID"}, "Bridge rejected profile picture (HTTP 400)"),
            (502, {"success": False, "message": "failed"}, "Bridge failed to retrieve profile picture (HTTP 502)"),
        ):
            with self.subTest(code=code, body=body):
                self.response.status_code = code
                self.response.iter_content.return_value = [json.dumps(body).encode()]
                self.assertEqual(
                    whatsapp.get_profile_picture(self.CHAT),
                    {"success": False, "message": message},
                )

    def test_request_failure_never_retries(self):
        import requests

        self.client.post.side_effect = requests.Timeout("fixture")
        self.assertEqual(
            whatsapp.get_profile_picture(self.CHAT),
            {"success": False, "message": "Bridge request failed"},
        )
        self.assertEqual(self.client.post.call_count, 1)


class TextSendTests(unittest.TestCase):
    """The bridge message id is surfaced only when it is a bounded token."""

    TOKEN = "0123456789abcdef" * 4
    RECIPIENT = "100@g.us"
    MESSAGE_ID = "3EB0C0FFEE1A2B3C4D5E6F"

    def setUp(self):
        self._env = patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.TOKEN,
                "WHATSAPP_MCP_ENABLE_TEXT_SEND": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": " 100@g.us , 100 ",
            },
        )
        self._env.start()
        self.addCleanup(self._env.stop)
        self._session_patch = patch("requests.Session", autospec=True)
        self.session = self._session_patch.start()
        self.addCleanup(self._session_patch.stop)
        self.client = self.session.return_value.__enter__.return_value
        self.client.post.return_value.status_code = 200
        self.client.post.return_value.json.return_value = {"success": True}

    def send(self, payload):
        self.client.post.return_value.json.return_value = payload
        return whatsapp.send_message(self.RECIPIENT, "Fixture")

    def test_success_surfaces_the_bridge_message_id(self):
        self.assertEqual(
            self.send({"success": True, "message": "Message sent", "message_id": self.MESSAGE_ID}),
            (True, "Message sent", self.MESSAGE_ID),
        )

    def test_absent_or_untrusted_ids_are_omitted(self):
        for payload in (
            {"success": True},
            {"success": True, "message_id": None},
            {"success": True, "message_id": ""},
            {"success": True, "message_id": "   "},
            {"success": True, "message_id": 5},
            {"success": True, "message_id": ["3EB0"]},
            {"success": True, "message_id": "3EB0\x00C0FFEE"},
            {"success": True, "message_id": "3EB0 C0FFEE"},
            {"success": True, "message_id": "x" * 129},
            {"success": True, "message_id": self.MESSAGE_ID * 10},
        ):
            with self.subTest(payload=str(payload)[:40]):
                self.assertEqual(self.send(payload), (True, "Message sent", None))

    def test_maximum_length_id_is_accepted(self):
        bounded = "A" * 128
        self.assertEqual(self.send({"success": True, "message_id": bounded}), (True, "Message sent", bounded))

    def test_failures_never_surface_an_id(self):
        self.assertEqual(
            self.send({"success": False, "message_id": self.MESSAGE_ID}),
            (False, "Bridge did not confirm the send; delivery may be unknown", None),
        )
        self.client.post.return_value.status_code = 502
        self.assertEqual(
            self.send({"success": True, "message_id": self.MESSAGE_ID}),
            (False, "Bridge failed to confirm delivery (HTTP 502); delivery may be unknown", None),
        )

    def test_disconnected_502_is_reported_without_uncertainty(self):
        self.client.post.return_value.status_code = 502
        self.assertEqual(
            self.send(
                {"success": False, "message": "Not connected to WhatsApp"}
            ),
            (False, "Not connected to WhatsApp", None),
        )

    def test_502_stays_ambiguous_without_the_exact_safe_contract(self):
        response = self.client.post.return_value
        response.status_code = 502
        generic = (
            "Bridge failed to confirm delivery (HTTP 502); "
            "delivery may be unknown"
        )
        for payload in (
            {
                "success": False,
                "message": "WhatsApp send failed; delivery may be unknown",
            },
            {"success": False, "message": "Not connected to WhatsApp "},
            {"success": False, "message": "unexpected bridge detail"},
            {"success": True, "message": "Not connected to WhatsApp"},
            {"success": 0, "message": "Not connected to WhatsApp"},
            {"message": "Not connected to WhatsApp"},
            "Not connected to WhatsApp",
            ["Not connected to WhatsApp"],
        ):
            with self.subTest(payload=payload):
                response.json.side_effect = None
                response.json.return_value = payload
                self.assertEqual(
                    whatsapp.send_message(self.RECIPIENT, "Fixture"),
                    (False, generic, None),
                )

        response.json.side_effect = ValueError("not json")
        response.text = "Not connected to WhatsApp"
        self.assertEqual(
            whatsapp.send_message(self.RECIPIENT, "Fixture"),
            (False, generic, None),
        )

        response.json.side_effect = None
        response.json.return_value = {
            "success": False,
            "message": "Not connected to WhatsApp",
        }
        for status, expected in (
            (400, "Bridge rejected the send (HTTP 400)"),
            (
                500,
                "Bridge failed to confirm delivery (HTTP 500); "
                "delivery may be unknown",
            ),
            (
                503,
                "Bridge failed to confirm delivery (HTTP 503); "
                "delivery may be unknown",
            ),
        ):
            with self.subTest(status=status):
                response.status_code = status
                self.assertEqual(
                    whatsapp.send_message(self.RECIPIENT, "Fixture"),
                    (False, expected, None),
                )

        response.status_code = 200
        self.assertEqual(
            whatsapp.send_message(self.RECIPIENT, "Fixture"),
            (
                False,
                "Bridge did not confirm the send; delivery may be unknown",
                None,
            ),
        )

        import requests

        self.client.post.side_effect = requests.Timeout("fixture")
        self.assertEqual(
            whatsapp.send_message(self.RECIPIENT, "Fixture"),
            (False, "Bridge request failed; delivery may be unknown", None),
        )

    def test_plain_send_404_is_not_reported_as_a_reply_target(self):
        self.client.post.return_value.status_code = 404
        self.assertEqual(
            whatsapp.send_message(self.RECIPIENT, "Fixture"),
            (False, "Bridge rejected the send (HTTP 404)", None),
        )

    def test_tool_result_keeps_the_legacy_shape_without_an_id(self):
        import main

        self.assertEqual(
            main.send_message(self.RECIPIENT, "Fixture"),
            {"success": True, "message": "Message sent", "status": "sent"},
        )
        self.assertNotIn("message_id", main.send_message(self.RECIPIENT, "Fixture"))

    def test_tool_result_adds_message_id_only_when_bounded(self):
        import main

        self.client.post.return_value.json.return_value = {"success": True, "message_id": self.MESSAGE_ID}
        self.assertEqual(
            main.send_message(self.RECIPIENT, "Fixture"),
            {
                "success": True,
                "message": "Message sent",
                "status": "sent",
                "message_id": self.MESSAGE_ID,
            },
        )
        self.client.post.return_value.json.return_value = {"success": True, "message_id": "bad\x1fid"}
        self.assertEqual(
            main.send_message(self.RECIPIENT, "Fixture"),
            {"success": True, "message": "Message sent", "status": "sent"},
        )


class SendReplyTargetTests(unittest.TestCase):
    """Optional quoted replies on whatsapp.send_message: fail-closed and bounded."""

    TOKEN = "0123456789abcdef" * 4
    CHAT = "100@g.us"
    REPLY = "3EB0REPLYTARGET001"

    def setUp(self):
        self._env = patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.TOKEN,
                "WHATSAPP_MCP_ENABLE_TEXT_SEND": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": "100@g.us,300@s.whatsapp.net",
            },
        )
        self._env.start()
        self.addCleanup(self._env.stop)
        self._session_patch = patch("requests.Session", autospec=True)
        self.session = self._session_patch.start()
        self.addCleanup(self._session_patch.stop)
        self.client = self.session.return_value.__enter__.return_value
        self.client.post.return_value.status_code = 200
        self.client.post.return_value.json.return_value = {"success": True}

    def test_omitted_reply_keeps_the_exact_two_key_payload(self):
        self.assertEqual(whatsapp.send_message(self.CHAT, "hello"), (True, "Message sent", None))
        assert self.client.post.call_args.kwargs["json"] == {"recipient": self.CHAT, "message": "hello"}

    def test_explicit_none_keeps_the_exact_two_key_payload(self):
        self.assertEqual(whatsapp.send_message(self.CHAT, "hello", None), (True, "Message sent", None))
        assert set(self.client.post.call_args.kwargs["json"]) == {"recipient", "message"}

    def test_provided_reply_adds_three_key_payload(self):
        self.assertEqual(whatsapp.send_message(self.CHAT, "hello", self.REPLY), (True, "Message sent", None))
        assert self.client.post.call_args.kwargs["json"] == {
            "recipient": self.CHAT,
            "message": "hello",
            "reply_to_message_id": self.REPLY,
        }

    def test_malformed_reply_tokens_are_refused_before_http(self):
        for reply in ("", "   ", "has space", "\x00", "a" * 129, "3EB0é"):
            with self.subTest(reply=reply):
                self.assertEqual(
                    whatsapp.send_message(self.CHAT, "hello", reply),
                    (False, "Invalid reply target", None),
                )
        self.session.assert_not_called()

    def test_reply_keeps_fail_closed_policy(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_TEXT_SEND": ""}):
            self.assertEqual(
                whatsapp.send_message(self.CHAT, "hello", self.REPLY),
                (False, "Text sending is disabled", None),
            )
        with patch.dict(os.environ, {"WHATSAPP_MCP_ALLOWED_RECIPIENTS": "300@s.whatsapp.net"}):
            self.assertEqual(
                whatsapp.send_message(self.CHAT, "hello", self.REPLY),
                (False, "Recipient is not allowed", None),
            )
        self.session.assert_not_called()

    def test_bridge_rejections_map_cleanly(self):
        for status, expected in (
            (404, "Reply target not found"),
            (409, "Reply target is not eligible"),
            (400, "Bridge rejected the send (HTTP 400)"),
            (503, "Bridge failed to confirm delivery (HTTP 503); delivery may be unknown"),
        ):
            with self.subTest(status=status):
                self.client.post.return_value.status_code = status
                self.assertEqual(whatsapp.send_message(self.CHAT, "hello", self.REPLY), (False, expected, None))

    def test_sdk_failure_surfaces_502(self):
        self.client.post.return_value.status_code = 502
        self.assertEqual(
            whatsapp.send_message(self.CHAT, "hello", self.REPLY),
            (False, "Bridge failed to confirm delivery (HTTP 502); delivery may be unknown", None),
        )

    def test_quoted_send_carries_the_bridge_message_id(self):
        self.client.post.return_value.json.return_value = {"success": True, "message_id": "3EB0QUOTEDID"}
        self.assertEqual(
            whatsapp.send_message(self.CHAT, "hello", self.REPLY),
            (True, "Message sent", "3EB0QUOTEDID"),
        )
        assert self.client.post.call_args.kwargs["json"]["reply_to_message_id"] == self.REPLY


class MentionAllTests(unittest.TestCase):
    """Optional group mention-all on whatsapp.send_message: group-only and bounded."""

    TOKEN = "0123456789abcdef" * 4
    GROUP = "100@g.us"
    LEGACY_GROUP = "100-200@g.us"
    REPLY = "3EB0MENTIONREPLY01"

    def setUp(self):
        self._env = patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.TOKEN,
                "WHATSAPP_MCP_ENABLE_TEXT_SEND": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": (
                    "100@g.us,100-200@g.us,300@s.whatsapp.net,300@lid"
                ),
            },
        )
        self._env.start()
        self.addCleanup(self._env.stop)
        self._session_patch = patch("requests.Session", autospec=True)
        self.session = self._session_patch.start()
        self.addCleanup(self._session_patch.stop)
        self.client = self.session.return_value.__enter__.return_value
        self.client.post.return_value.status_code = 200
        self.client.post.return_value.json.return_value = {"success": True}

    def test_omitted_and_false_keep_the_exact_prior_payload(self):
        self.assertEqual(
            whatsapp.send_message(self.GROUP, "hello"),
            (True, "Message sent", None),
        )
        assert self.client.post.call_args.kwargs["json"] == {
            "recipient": self.GROUP,
            "message": "hello",
        }
        self.assertEqual(
            whatsapp.send_message(self.GROUP, "hello", None, False),
            (True, "Message sent", None),
        )
        assert self.client.post.call_args.kwargs["json"] == {
            "recipient": self.GROUP,
            "message": "hello",
        }
        self.assertEqual(
            whatsapp.send_message(self.GROUP, "hello", self.REPLY, False),
            (True, "Message sent", None),
        )
        assert self.client.post.call_args.kwargs["json"] == {
            "recipient": self.GROUP,
            "message": "hello",
            "reply_to_message_id": self.REPLY,
        }

    def test_true_group_adds_only_the_mention_flag(self):
        for group in (self.GROUP, self.LEGACY_GROUP):
            with self.subTest(group=group):
                self.assertEqual(
                    whatsapp.send_message(group, "hello @all", None, True),
                    (True, "Message sent", None),
                )
                assert self.client.post.call_args.kwargs["json"] == {
                    "recipient": group,
                    "message": "hello @all",
                    "mention_all": True,
                }

    def test_true_group_with_reply_has_both_keys(self):
        self.assertEqual(
            whatsapp.send_message(self.GROUP, "hello @all", self.REPLY, True),
            (True, "Message sent", None),
        )
        assert self.client.post.call_args.kwargs["json"] == {
            "recipient": self.GROUP,
            "message": "hello @all",
            "reply_to_message_id": self.REPLY,
            "mention_all": True,
        }

    def test_non_group_mention_all_is_refused_before_http(self):
        for recipient in (
            "300@s.whatsapp.net",
            "300@lid",
            "100",
            "100@c.us",
            "100@g.us.evil",
            " 100@g.us",
        ):
            with self.subTest(recipient=recipient):
                self.assertEqual(
                    whatsapp.send_message(recipient, "hello @all", None, True),
                    (False, "Mention-all requires a group recipient", None),
                )
        with patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_APPROVAL_QUEUE": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": "",
            },
        ):
            self.assertEqual(
                whatsapp.send_message("300@s.whatsapp.net", "hello @all", None, True),
                (False, "Mention-all requires a group recipient", None),
            )
            self.assertEqual(
                mcp_main_send("300@lid", "hello @all", None, True),
                {
                    "success": False,
                    "message": "Mention-all requires a group recipient",
                    "status": "rejected",
                },
            )
        self.session.assert_not_called()

    def test_non_bool_mention_all_is_refused_before_http(self):
        for invalid in (None, 1, 0, "true", [], {}):
            with self.subTest(invalid=invalid):
                self.assertEqual(
                    whatsapp.send_message(
                        self.GROUP, "hello", None, cast(Any, invalid)
                    ),
                    (False, "Invalid mention-all flag", None),
                )
                self.assertEqual(
                    mcp_main_send(self.GROUP, "hello", None, invalid),
                    {
                        "success": False,
                        "message": "Invalid mention-all flag",
                        "status": "rejected",
                    },
                )
        self.session.assert_not_called()

    def test_existing_text_gates_still_apply(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_TEXT_SEND": ""}):
            self.assertEqual(
                whatsapp.send_message(self.GROUP, "hello", None, True),
                (False, "Text sending is disabled", None),
            )
        with patch.dict(
            os.environ, {"WHATSAPP_MCP_ALLOWED_RECIPIENTS": "300@s.whatsapp.net"}
        ):
            self.assertEqual(
                whatsapp.send_message("999@g.us", "hello", None, True),
                (False, "Recipient is not allowed", None),
            )
        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": ""}):
            self.assertEqual(
                whatsapp.send_message(self.GROUP, "hello", None, True),
                (False, "Bridge credential is not configured", None),
            )
        self.assertEqual(
            whatsapp.send_message(self.GROUP, "hello", "bad id", True),
            (False, "Invalid reply target", None),
        )
        self.session.assert_not_called()

    def test_bridge_409_maps_mention_unavailable_and_reply_ineligible(self):
        self.client.post.return_value.status_code = 409
        self.client.post.return_value.json.return_value = {
            "success": False,
            "message": "Group mention target is not available",
        }
        self.assertEqual(
            whatsapp.send_message(self.GROUP, "hello @all", None, True),
            (False, "Group mention target is not available", None),
        )
        for payload in (
            {"success": False, "message": "Reply target is not eligible"},
            {"success": True, "message": "Group mention target is not available"},
            {"message": "Group mention target is not available"},
            {"success": False, "message": "unexpected"},
            ["Group mention target is not available"],
        ):
            with self.subTest(payload=payload):
                self.client.post.return_value.json.return_value = payload
                self.assertEqual(
                    whatsapp.send_message(self.GROUP, "hello", None, True),
                    (False, "Reply target is not eligible", None),
                )

    def test_success_message_id_and_pending_approval_are_unchanged(self):
        self.client.post.return_value.json.return_value = {
            "success": True,
            "message_id": "3EB0MENTIONID01",
        }
        self.assertEqual(
            whatsapp.send_message(self.GROUP, "hello @all", None, True),
            (True, "Message sent", "3EB0MENTIONID01"),
        )
        approval_id = "apr_0123456789abcdef"
        self.client.post.return_value.status_code = 202
        self.client.post.return_value.json.return_value = {
            "success": False,
            "status": "pending_approval",
            "approval_id": approval_id,
            "message": "untrusted bridge text",
        }
        with patch.dict(os.environ, {"WHATSAPP_MCP_APPROVAL_QUEUE": "1"}):
            ok, msg, mid = whatsapp.send_message("999@g.us", "hello @all", None, True)
        self.assertFalse(ok)
        self.assertIsNone(mid)
        self.assertTrue(msg.startswith(f"Pending approval ({approval_id})"))
        self.assertNotIn("untrusted bridge text", msg)

    def test_mcp_tool_passes_mention_all_with_unchanged_result_shape(self):
        self.client.post.return_value.json.return_value = {
            "success": True,
            "message_id": "3EB0TOOLID01",
        }
        self.assertEqual(
            mcp_main_send(self.GROUP, "hello @all", mention_all=True),
            {
                "success": True,
                "message": "Message sent",
                "status": "sent",
                "message_id": "3EB0TOOLID01",
            },
        )
        assert self.client.post.call_args.kwargs["json"] == {
            "recipient": self.GROUP,
            "message": "hello @all",
            "mention_all": True,
        }


def mcp_main_send(*args, **kwargs):
    import main

    return main.send_message(*args, **kwargs)


class MediaActionTests(unittest.TestCase):
    """Fail-closed opt-in gates and HTTP mappings for media send/download."""

    TOKEN = "0123456789abcdef" * 4
    CHAT = "100@g.us"
    PATH = "nested/photo.png"

    def setUp(self):
        self._env = patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.TOKEN,
                "WHATSAPP_MCP_ENABLE_MEDIA_SEND": "1",
                "WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": " 100@g.us , 100 ",
            },
        )
        self._env.start()
        self.addCleanup(self._env.stop)
        self._session_patch = patch("requests.Session", autospec=True)
        self.session = self._session_patch.start()
        self.addCleanup(self._session_patch.stop)
        self.client = self.session.return_value.__enter__.return_value
        self.client.post.return_value.status_code = 200
        self.client.post.return_value.json.return_value = {"success": True}

    def test_both_actions_are_disabled_without_opt_in_or_http(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_MEDIA_SEND": "", "WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD": ""}):
            self.assertEqual(whatsapp.send_file(self.CHAT, self.PATH), (False, "Media sending is disabled"))
            self.assertEqual(whatsapp.send_audio_message(self.CHAT, self.PATH), (False, "Media sending is disabled"))
            self.assertEqual(
                whatsapp.download_media("MSG1", self.CHAT),
                (False, "Media downloads are disabled", None),
            )
        self.session.assert_not_called()

    def test_paths_and_identifiers_fail_before_http(self):
        for path in ("", "/etc/passwd", "../photo.png", "nested/../photo.png", "nested//photo.png", "C:\\photo.png", "a\\b.png"):
            with self.subTest(path=path):
                self.assertEqual(whatsapp.send_file(self.CHAT, path), (False, "Invalid media path"))
        for message_id in ("", "   ", "bad\x00id", "x" * 129):
            with self.subTest(message_id=message_id[:8]):
                self.assertEqual(
                    whatsapp.download_media(message_id, self.CHAT),
                    (False, "Invalid message id", None),
                )
        self.session.assert_not_called()

    def test_recipient_and_token_fail_before_http(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_ALLOWED_RECIPIENTS": "200@g.us"}):
            self.assertEqual(whatsapp.send_file(self.CHAT, self.PATH), (False, "Recipient is not allowed"))
            self.assertEqual(
                whatsapp.download_media("MSG1", self.CHAT),
                (False, "Recipient is not allowed", None),
            )
        self.assertEqual(
            whatsapp.download_media("MSG1", "not a jid"),
            (False, "Invalid chat JID", None),
        )
        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": ""}):
            self.assertEqual(whatsapp.send_file(self.CHAT, self.PATH), (False, "Bridge credential is not configured"))
            self.assertEqual(
                whatsapp.download_media("MSG1", self.CHAT),
                (False, "Bridge credential is not configured", None),
            )
        self.session.assert_not_called()

    def test_send_file_and_audio_use_exact_payloads(self):
        self.assertEqual(whatsapp.send_file(self.CHAT, self.PATH), (True, "Media sent"))
        self.client.post.assert_called_once_with(
            "http://127.0.0.1:8080/api/send",
            json={"recipient": self.CHAT, "media_path": self.PATH},
            headers={"Authorization": f"Bearer {self.TOKEN}"},
            allow_redirects=False,
            timeout=(3, 32),
        )
        self.assertIs(self.client.trust_env, False)

        self.client.post.reset_mock()
        self.assertEqual(whatsapp.send_audio_message(self.CHAT, "voice.ogg"), (True, "Media sent"))
        assert self.client.post.call_args.kwargs["json"] == {
            "recipient": self.CHAT,
            "media_path": "voice.ogg",
            "media_type": "audio",
        }

    def test_send_file_caption_payload_and_validation(self):
        self.assertEqual(whatsapp.send_file(self.CHAT, self.PATH, "line one\nline two\ttab"), (True, "Media sent"))
        assert self.client.post.call_args.kwargs["json"] == {
            "recipient": self.CHAT,
            "media_path": self.PATH,
            "caption": "line one\nline two\ttab",
        }
        self.client.post.reset_mock()
        for caption in ("bad\x01caption", "a" * 1025, "\U0001F600" * 1024 + "x"):
            with self.subTest(caption=caption[:12]):
                self.assertEqual(whatsapp.send_file(self.CHAT, self.PATH, caption), (False, "Invalid caption"))
        self.assertEqual(whatsapp._send_media(self.CHAT, "voice.ogg", "audio", "not allowed"), (False, "Captions are not supported for audio"))
        self.client.post.assert_not_called()

    def test_send_mappings_are_distinct(self):
        for code, body, message in (
            (400, "Invalid media path\n", "Invalid media path"),
            (400, '{"success":false,"message":"Media file is empty"}', "Media file is empty"),
            (403, "Media sending is disabled\n", "Media sending is disabled"),
            (413, "Media file is too large\n", "Media file is too large"),
            (502, '{"success":false,"message":"Media upload failed; delivery may be unknown"}', "Media upload failed; delivery may be unknown"),
            (500, '{"success":false,"message":"untrusted detail"}', "Bridge failed to confirm delivery (HTTP 500); delivery may be unknown"),
        ):
            with self.subTest(code=code, body=body[:30]):
                self.client.post.return_value.status_code = code
                self.client.post.return_value.text = body
                if body.startswith("{"):
                    self.client.post.return_value.json.side_effect = None
                    self.client.post.return_value.json.return_value = json.loads(body)
                else:
                    self.client.post.return_value.json.side_effect = ValueError("not json")
                self.assertEqual(whatsapp.send_file(self.CHAT, self.PATH), (False, message))
        self.client.post.return_value.status_code = 502
        self.client.post.return_value.text = ""
        self.client.post.return_value.json.side_effect = ValueError("not json")
        self.assertEqual(
            whatsapp.send_file(self.CHAT, self.PATH),
            (False, "Bridge failed to confirm delivery (HTTP 502); delivery may be unknown"),
        )

    def test_download_maps_success_and_errors(self):
        self.client.post.return_value.json.return_value = {
            "success": True,
            "message": "Media downloaded",
            "filename": "photo.png",
            "path": "/private/cache/photo.png",
        }
        self.assertEqual(
            whatsapp.download_media("MSG1", self.CHAT),
            (True, "Media downloaded", "/private/cache/photo.png"),
        )
        assert self.client.post.call_args.kwargs["json"] == {"chat_jid": self.CHAT, "message_id": "MSG1"}
        assert self.client.post.call_args.kwargs["timeout"] == (3, 32)
        for code, message in (
            (404, "Message target not found"),
            (409, "Message target is not eligible"),
            (403, "Media downloads are disabled"),
            (400, "Invalid media request"),
            (502, "Bridge failed to download media (HTTP 502)"),
        ):
            with self.subTest(code=code):
                self.client.post.return_value.status_code = code
                self.assertEqual(whatsapp.download_media("MSG1", self.CHAT), (False, message, None))

    def test_download_rejects_untrusted_paths(self):
        for path in ("", "relative/photo.png", 5, ["/private/cache/x"]):
            with self.subTest(path=path):
                self.client.post.return_value.status_code = 200
                self.client.post.return_value.json.return_value = {"success": True, "path": path}
                self.assertEqual(
                    whatsapp.download_media("MSG1", self.CHAT),
                    (False, "Invalid bridge response", None),
                )

    def test_tool_results_keep_legacy_shape_and_add_path_only_on_success(self):
        import main

        self.client.post.return_value.status_code = 200
        self.client.post.return_value.json.return_value = {"success": True}
        self.assertEqual(main.send_file(self.CHAT, self.PATH), {"success": True, "message": "Media sent"})
        self.client.post.return_value.json.return_value = {"success": True, "path": "/private/cache/photo.png"}
        self.assertEqual(
            main.download_media("MSG1", self.CHAT),
            {"success": True, "message": "Media downloaded", "path": "/private/cache/photo.png"},
        )
        self.client.post.return_value.status_code = 404
        self.assertEqual(
            main.download_media("MSG1", self.CHAT),
            {"success": False, "message": "Message target not found"},
        )


class ActionSendTests(unittest.TestCase):
    """Fail-closed HTTP contracts for edit, revoke and mark-read tools."""

    TOKEN = "0123456789abcdef" * 4
    CHAT = "100@g.us"

    def setUp(self):
        self._env = patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.TOKEN,
                "WHATSAPP_MCP_ENABLE_MESSAGE_EDIT": "1",
                "WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE": "1",
                "WHATSAPP_MCP_ENABLE_MARK_READ": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": " 100@g.us , 100 ",
            },
        )
        self._env.start()
        self.addCleanup(self._env.stop)
        self._session_patch = patch("requests.Session", autospec=True)
        self.session = self._session_patch.start()
        self.addCleanup(self._session_patch.stop)
        self.client = self.session.return_value.__enter__.return_value
        self.client.post.return_value.status_code = 200
        self.client.post.return_value.json.return_value = {"success": True}

    def test_each_action_has_an_independent_gate(self):
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_MESSAGE_EDIT": ""}):
            self.assertEqual(
                whatsapp.edit_message(self.CHAT, "MSG1", "new"),
                (False, "Message editing is disabled"),
            )
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_MESSAGE_REVOKE": ""}):
            self.assertEqual(
                whatsapp.revoke_message(self.CHAT, "MSG1"),
                (False, "Message revocation is disabled"),
            )
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_MARK_READ": ""}):
            self.assertEqual(
                whatsapp.mark_read(self.CHAT, ["MSG1"]),
                (False, "Read receipts are disabled"),
            )
        self.session.assert_not_called()

    def test_allowlist_and_token_are_checked_before_http(self):
        for chat in ("100", "100@s.whatsapp.net", "100@lid", "200@g.us", " 100@g.us", "100@g.us "):
            with self.subTest(chat=chat):
                self.assertEqual(whatsapp.edit_message(chat, "MSG1", "new"), (False, "Recipient is not allowed"))
                self.assertEqual(whatsapp.revoke_message(chat, "MSG1"), (False, "Recipient is not allowed"))
                self.assertEqual(whatsapp.mark_read(chat, ["MSG1"]), (False, "Recipient is not allowed"))
        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": ""}):
            self.assertEqual(
                whatsapp.edit_message(self.CHAT, "MSG1", "new"),
                (False, "Bridge credential is not configured"),
            )
        self.session.assert_not_called()

    def test_edit_validation_is_bounded_and_trimmed(self):
        self.assertEqual(whatsapp.edit_message(self.CHAT, "   ", "new"), (False, "Message id is required"))
        self.assertEqual(whatsapp.edit_message(self.CHAT, "x" * 129, "new"), (False, "Message id is required"))
        self.assertEqual(whatsapp.edit_message(self.CHAT, "é" * 65, "new"), (False, "Message id is required"))
        self.assertEqual(whatsapp.edit_message(self.CHAT, "MSG1", "   "), (False, "Message is required"))
        self.assertEqual(whatsapp.edit_message(self.CHAT, "MSG1", "👍" * 1366), (False, "Message is too long"))
        self.assertEqual(
            whatsapp.edit_message(self.CHAT, " MSG1 ", "  new text  "),
            (True, "Message edited"),
        )
        self.client.post.assert_called_once_with(
            "http://127.0.0.1:8080/api/edit",
            json={"chat_jid": self.CHAT, "message_id": "MSG1", "message": "new text"},
            headers={"Authorization": f"Bearer {self.TOKEN}"},
            allow_redirects=False,
            timeout=(3, 32),
        )
        self.assertIs(self.client.trust_env, False)

    def test_action_ids_use_utf8_byte_limit(self):
        self.client.reset_mock()
        self.assertEqual(whatsapp.edit_message(self.CHAT, "é" * 64, "new"), (True, "Message edited"))
        self.assertEqual(whatsapp.revoke_message(self.CHAT, "é" * 64), (True, "Message revoked"))
        self.assertEqual(whatsapp.mark_read(self.CHAT, ["é" * 64]), (True, "Messages marked read"))
        self.session.reset_mock()
        self.client.reset_mock()
        self.assertEqual(whatsapp.revoke_message(self.CHAT, "é" * 65), (False, "Message id is required"))
        self.assertEqual(whatsapp.mark_read(self.CHAT, ["é" * 65]), (False, "Invalid message id"))
        self.session.assert_not_called()

    def test_revoke_posts_exactly_once(self):
        self.assertEqual(whatsapp.revoke_message(self.CHAT, " MSG1 "), (True, "Message revoked"))
        self.client.post.assert_called_once_with(
            "http://127.0.0.1:8080/api/revoke",
            json={"chat_jid": self.CHAT, "message_id": "MSG1"},
            headers={"Authorization": f"Bearer {self.TOKEN}"},
            allow_redirects=False,
            timeout=(3, 32),
        )

    def test_mark_read_deduplicates_in_first_seen_order(self):
        self.assertEqual(
            whatsapp.mark_read(self.CHAT, [" B ", "A", "B", "C", "A"]),
            (True, "Messages marked read"),
        )
        self.client.post.assert_called_once_with(
            "http://127.0.0.1:8080/api/mark-read",
            json={"chat_jid": self.CHAT, "message_ids": ["B", "A", "C"]},
            headers={"Authorization": f"Bearer {self.TOKEN}"},
            allow_redirects=False,
            timeout=(3, 32),
        )

    def test_mark_read_rejects_malformed_lists(self):
        for ids in ([], ["x"] * 51, [""], ["   "], ["x" * 129], ["é" * 65], "MSG1", None, [5]):
            with self.subTest(ids=str(ids)[:20]):
                self.assertFalse(whatsapp.mark_read(self.CHAT, ids)[0])  # type: ignore[arg-type]
        self.session.assert_not_called()

    def test_target_and_transport_errors_are_distinct(self):
        cases = (
            (404, {}, "Message target not found"),
            (409, {}, "Message target is not eligible"),
            (400, {}, "Bridge rejected the edit (HTTP 400)"),
            (403, {}, "Bridge rejected the edit (HTTP 403)"),
            (502, {}, "Bridge failed to confirm the edit (HTTP 502); delivery may be unknown"),
        )
        for status, payload, expected in cases:
            with self.subTest(status=status):
                self.client.post.return_value.status_code = status
                self.client.post.return_value.json.return_value = payload
                self.assertEqual(whatsapp.edit_message(self.CHAT, "MSG1", "new"), (False, expected))
        self.client.post.return_value.status_code = 200
        self.client.post.return_value.json.return_value = {"success": False}
        self.assertEqual(
            whatsapp.edit_message(self.CHAT, "MSG1", "new"),
            (False, "Bridge did not confirm the edit; delivery may be unknown"),
        )
        import requests

        self.client.post.side_effect = requests.Timeout("fixture")
        self.assertEqual(
            whatsapp.revoke_message(self.CHAT, "MSG1"),
            (False, "Bridge request failed; delivery may be unknown"),
        )

    def test_main_tool_results_are_flat_and_do_not_echo_payloads(self):
        import main

        self.assertEqual(
            main.edit_message(self.CHAT, "MSG1", "new text"),
            {"success": True, "message": "Message edited"},
        )
        self.assertEqual(
            main.revoke_message(self.CHAT, "MSG1"),
            {"success": True, "message": "Message revoked"},
        )
        self.assertEqual(
            main.mark_read(self.CHAT, ["MSG1", "MSG1"]),
            {"success": True, "message": "Messages marked read"},
        )


class MainEntrypointTests(unittest.TestCase):
    def test_packaged_main_requires_absolute_data_dir(self):
        import main

        for env in ({}, {"WHATSAPP_MCP_DATA_DIR": "relative/store"}):
            with (
                self.subTest(env=env),
                patch.object(main, "__package__", "whatsapp_mcp_server"),
                patch.dict(os.environ, env, clear=True),
                patch.object(main.mcp, "run") as run_mock,
            ):
                with self.assertRaises(SystemExit) as ctx:
                    main.main()
                self.assertEqual(str(ctx.exception), "WHATSAPP_MCP_DATA_DIR must be absolute")
                run_mock.assert_not_called()

    def test_main_runs_stdio_when_packaged_with_absolute_data_dir_or_unpacked(self):
        import main

        data_dir = self.enterContext(TemporaryDirectory())
        for package, env in (
            ("whatsapp_mcp_server", {"WHATSAPP_MCP_DATA_DIR": data_dir}),
            ("", {}),
        ):
            with (
                self.subTest(package=package),
                patch.object(main, "__package__", package),
                patch.dict(os.environ, env, clear=True),
                patch.object(main.mcp, "run") as run_mock,
            ):
                main.main()
                run_mock.assert_called_once_with(transport="stdio")
