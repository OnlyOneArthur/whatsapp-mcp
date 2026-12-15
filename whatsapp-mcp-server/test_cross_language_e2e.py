"""Real Go-bridge <-> Python cross-language contract checks.

The Go test TestCrossLanguageBridgePythonE2E starts ephemeral loopback servers
with the real bridge HTTP routes and real SQLite store, then invokes this file
with WHATSAPP_MCP_CROSS_LANGUAGE_MANIFEST pointing at the fixture manifest.
Normal unittest discovery skips it because no bridge server is running.
"""

from __future__ import annotations

import json
import os
import re
import unittest
from datetime import UTC, datetime
from pathlib import Path
from unittest.mock import patch

import requests

import whatsapp

MANIFEST_PATH = os.environ.get("WHATSAPP_MCP_CROSS_LANGUAGE_MANIFEST")
MESSAGE_ID = re.compile(r"[A-Za-z0-9._:-]{1,128}")


@unittest.skipUnless(
    MANIFEST_PATH, "requires WHATSAPP_MCP_CROSS_LANGUAGE_MANIFEST from the Go E2E test"
)
class CrossLanguageBridgeE2ETests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        manifest_path = MANIFEST_PATH
        if manifest_path is None:
            raise unittest.SkipTest("missing cross-language manifest")
        cls.manifest = json.loads(Path(manifest_path).read_text(encoding="utf-8"))
        cls.original_base_url = whatsapp.WHATSAPP_API_BASE_URL

    def setUp(self):
        whatsapp.WHATSAPP_API_BASE_URL = self.manifest["base_url"]

    def tearDown(self):
        whatsapp.WHATSAPP_API_BASE_URL = self.original_base_url

    def test_real_bridge_roundtrip(self):
        manifest = self.manifest
        self.assertEqual(
            Path(os.environ["WHATSAPP_MCP_DATA_DIR"]),
            Path(manifest["data_dir"]),
        )

        # a. Schema round-trip through the real Go-created messages.db.
        direct_messages = whatsapp.list_messages(
            chat_jid=manifest["direct_chat"], limit=50, include_context=False
        )
        for expected in (
            manifest["direct_target_content"],
            manifest["latest_content"],
            manifest["edited_content"],
            manifest["revoked_placeholder"],
            manifest["media_content"],
        ):
            self.assertIn(expected, direct_messages)
        self.assertNotIn("Before edit", direct_messages)
        self.assertNotIn("Secret fixture text", direct_messages)
        self.assertIn(
            f"[image - Message ID: {manifest['media_id']} "
            f"- Chat JID: {manifest['direct_chat']}]",
            direct_messages,
        )
        group_messages = whatsapp.list_messages(
            chat_jid=manifest["group_chat"], limit=50, include_context=False
        )
        self.assertIn(manifest["group_content"], group_messages)
        self.assertNotIn("Group fixture text", group_messages.replace(
            manifest["group_content"], ""
        ))

        edited = whatsapp.get_message_context(
            manifest["edited_id"],
            before=1,
            after=1,
            chat_jid=manifest["direct_chat"],
        )
        self.assertEqual(edited.message.id, manifest["edited_id"])
        self.assertEqual(edited.message.content, manifest["edited_content"])
        self.assertEqual(edited.message.chat_jid, manifest["direct_chat"])

        revoked = whatsapp.get_message_context(
            manifest["revoked_id"],
            before=1,
            after=1,
            chat_jid=manifest["direct_chat"],
        )
        self.assertEqual(revoked.message.id, manifest["revoked_id"])
        self.assertEqual(revoked.message.content, manifest["revoked_placeholder"])
        self.assertEqual(revoked.message.chat_jid, manifest["direct_chat"])

        direct_chat = whatsapp.get_chat(manifest["direct_chat"])
        if direct_chat is None:
            self.fail("direct chat is missing from the Go-created database")
        self.assertEqual(direct_chat.jid, manifest["direct_chat"])
        self.assertEqual(direct_chat.name, manifest["direct_name"])
        self.assertEqual(direct_chat.last_message, manifest["latest_content"])
        self.assertEqual(direct_chat.last_sender, manifest["direct_chat"])
        self.assertFalse(direct_chat.last_is_from_me)
        stored_time = direct_chat.last_message_time
        if stored_time is None:
            self.fail("direct chat last_message_time is missing")
        if stored_time.tzinfo is None:
            latest_time = stored_time.replace(tzinfo=UTC)
        else:
            latest_time = stored_time.astimezone(UTC)
        self.assertEqual(
            latest_time,
            datetime(2026, 1, 2, 3, 4, 6, tzinfo=UTC),
        )

        group_chat = whatsapp.get_chat(manifest["group_chat"])
        if group_chat is None:
            self.fail("group chat is missing from the Go-created database")
        self.assertEqual(group_chat.name, manifest["group_name"])
        self.assertEqual(group_chat.last_message, manifest["group_content"])
        self.assertEqual(group_chat.last_sender, manifest["group_author"])
        self.assertFalse(group_chat.last_is_from_me)

        direct_interaction = whatsapp.get_last_interaction(manifest["direct_chat"])
        if direct_interaction is None:
            self.fail("direct interaction is missing from the Go-created database")
        self.assertIn(f"[id: {manifest['latest_id']}]", direct_interaction)
        self.assertIn(manifest["latest_content"], direct_interaction)
        self.assertIn(manifest["direct_name"], direct_interaction)

        group_interaction = whatsapp.get_last_interaction(manifest["group_author"])
        if group_interaction is None:
            self.fail("group interaction is missing from the Go-created database")
        self.assertIn(f"[id: {manifest['group_target_id']}]", group_interaction)
        self.assertIn(manifest["group_content"], group_interaction)
        self.assertIn(manifest["group_name"], group_interaction)

        # b. Real HTTP /api/send, including startup state and auth failures.
        whatsapp.WHATSAPP_API_BASE_URL = manifest["startup_base_url"]
        self.assertEqual(
            whatsapp.send_message(manifest["direct_chat"], "Startup state probe"),
            (False, "Bridge rejected the send (HTTP 404)", None),
        )
        whatsapp.WHATSAPP_API_BASE_URL = manifest["base_url"]

        with patch.dict(
            os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": "f" * 64}
        ):
            self.assertEqual(
                whatsapp.send_message(manifest["direct_chat"], "Wrong token probe"),
                (False, "Bridge rejected the send (HTTP 401)", None),
            )

        ok, message, message_id = whatsapp.send_message(
            manifest["direct_chat"], "Cross-language outgoing text"
        )
        self.assertTrue(ok)
        self.assertEqual(message, "Message sent")
        if not isinstance(message_id, str):
            self.fail("plain send response is missing message_id")
        self.assertRegex(message_id, MESSAGE_ID)

        after_send = whatsapp.list_messages(
            chat_jid=manifest["direct_chat"], limit=50, include_context=False
        )
        self.assertIn("Cross-language outgoing text", after_send)
        self.assertIn(f"[id: {message_id}]", after_send)
        sent_context = whatsapp.get_message_context(
            message_id, before=1, after=1, chat_jid=manifest["direct_chat"]
        )
        self.assertEqual(sent_context.message.id, message_id)
        self.assertEqual(sent_context.message.content, "Cross-language outgoing text")
        self.assertEqual(sent_context.message.sender, manifest["own_jid"])
        self.assertEqual(sent_context.message.chat_jid, manifest["direct_chat"])
        self.assertTrue(sent_context.message.is_from_me)

        ok, message, reply_sent_id = whatsapp.send_message(
            manifest["direct_chat"],
            "Quoted reply text",
            reply_to_message_id=manifest["direct_target_id"],
        )
        self.assertTrue(ok)
        self.assertEqual(message, "Message sent")
        if not isinstance(reply_sent_id, str):
            self.fail("quoted reply response is missing message_id")
        self.assertRegex(reply_sent_id, MESSAGE_ID)

        self.assertEqual(
            whatsapp.send_message(
                manifest["direct_chat"],
                "Missing reply target probe",
                reply_to_message_id=manifest["missing_id"],
            ),
            (False, "Reply target not found", None),
        )
        self.assertEqual(
            whatsapp.send_message(
                manifest["direct_chat"],
                "Revoked reply target probe",
                reply_to_message_id=manifest["revoked_id"],
            ),
            (False, "Reply target is not eligible", None),
        )
        self.assertEqual(
            whatsapp.send_message(
                manifest["failure_recipient"], "Fake transport failure probe"
            ),
            (
                False,
                "Bridge failed to confirm delivery (HTTP 502); delivery may be unknown",
                None,
            ),
        )

        # c. Real HTTP /api/react.
        emoji_family = "\U0001F468\u200d\U0001F469\u200d\U0001F467"
        emoji_fire = "\u2764\ufe0f\u200d\U0001F525"
        self.assertEqual(
            whatsapp.send_reaction(
                manifest["group_chat"], manifest["group_target_id"], emoji_family
            ),
            (True, "Reaction sent"),
        )
        self.assertEqual(
            whatsapp.send_reaction(
                manifest["direct_chat"], manifest["direct_target_id"], emoji_fire
            ),
            (True, "Reaction sent"),
        )
        self.assertEqual(
            whatsapp.send_reaction(
                manifest["group_chat"], manifest["group_target_id"], "\u202e\U0001F44D"
            ),
            (False, "Invalid emoji"),
        )
        with requests.Session() as session:
            session.trust_env = False
            response = session.post(
                f"{manifest['base_url']}/react",
                json={
                    "chat_jid": manifest["group_chat"],
                    "message_id": manifest["group_target_id"],
                    "emoji": "\u202e\U0001F44D",
                },
                headers={
                    "Authorization": f"Bearer {manifest['token']}"
                },
                allow_redirects=False,
                timeout=(3, 25),
            )
        self.assertEqual(response.status_code, 400)
        self.assertIn("Invalid emoji", response.text)

        self.assertEqual(
            whatsapp.send_reaction(
                manifest["group_chat"], manifest["missing_id"], emoji_family
            ),
            (False, "Message target not found"),
        )
        self.assertEqual(
            whatsapp.send_reaction(
                manifest["direct_chat"], manifest["revoked_id"], emoji_family
            ),
            (False, "Message target is not eligible"),
        )

        # d. Real HTTP /api/edit, /api/revoke and /api/mark-read.
        self.assertEqual(
            whatsapp.edit_message(
                manifest["direct_chat"], manifest["action_edit_id"], manifest["action_edit_after"]
            ),
            (True, "Message edited"),
        )
        edited_action = whatsapp.get_message_context(
            manifest["action_edit_id"], before=0, after=0, chat_jid=manifest["direct_chat"]
        )
        self.assertEqual(edited_action.message.content, manifest["action_edit_after"])
        self.assertEqual(
            whatsapp.edit_message(
                manifest["direct_chat"], manifest["direct_target_id"], "incoming edit"
            ),
            (False, "Message target is not eligible"),
        )
        self.assertEqual(
            whatsapp.edit_message(manifest["direct_chat"], manifest["missing_id"], "missing edit"),
            (False, "Message target not found"),
        )
        self.assertEqual(
            whatsapp.revoke_message(manifest["direct_chat"], manifest["action_revoke_id"]),
            (True, "Message revoked"),
        )
        revoked_action = whatsapp.get_message_context(
            manifest["action_revoke_id"], before=0, after=0, chat_jid=manifest["direct_chat"]
        )
        self.assertEqual(revoked_action.message.content, manifest["revoked_placeholder"])
        self.assertEqual(
            whatsapp.revoke_message(manifest["direct_chat"], manifest["action_revoke_id"]),
            (False, "Message target is not eligible"),
        )
        self.assertEqual(
            whatsapp.mark_read(
                manifest["direct_chat"], [manifest["direct_target_id"], manifest["direct_target_id"]]
            ),
            (True, "Messages marked read"),
        )
        self.assertEqual(
            whatsapp.mark_read(manifest["group_chat"], [manifest["group_target_id"]]),
            (True, "Messages marked read"),
        )
        self.assertEqual(
            whatsapp.mark_read(manifest["direct_chat"], [manifest["action_edit_id"]]),
            (False, "Message target is not eligible"),
        )
        self.assertEqual(
            whatsapp.mark_read(manifest["direct_chat"], [manifest["missing_id"]]),
            (False, "Message target not found"),
        )

        # e. Real HTTP media-disabled responses (403), plus tool-level refusal.
        self.assertEqual(
            whatsapp.send_file(manifest["direct_chat"], "fixture.jpg"),
            (False, "Media is disabled"),
        )
        self.assertEqual(
            whatsapp.send_audio_message(manifest["direct_chat"], "fixture.ogg"),
            (False, "Media is disabled"),
        )
        with requests.Session() as session:
            session.trust_env = False
            headers = {"Authorization": f"Bearer {manifest['token']}"}
            download = session.post(
                f"{manifest['base_url']}/download",
                headers=headers,
                allow_redirects=False,
                timeout=(3, 25),
            )
            media_send = session.post(
                f"{manifest['base_url']}/send",
                json={
                    "recipient": manifest["direct_chat"],
                    "message": "Media probe",
                    "media_path": "fixture.jpg",
                },
                headers=headers,
                allow_redirects=False,
                timeout=(3, 25),
            )
        self.assertEqual(download.status_code, 403)
        self.assertIn("Media is disabled", download.text)
        self.assertEqual(media_send.status_code, 403)
        self.assertIn("Media is disabled", media_send.text)


if __name__ == "__main__":
    unittest.main()
