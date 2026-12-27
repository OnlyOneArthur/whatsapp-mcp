"""Real Go-bridge <-> Python cross-language contract checks.

The Go test TestCrossLanguageE2E starts ephemeral loopback servers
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

import fts_index
import main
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

        contacts = whatsapp.search_contacts(manifest["direct_name"])
        self.assertEqual(
            [(contact.jid, contact.name) for contact in contacts],
            [(manifest["direct_chat"], manifest["direct_name"])],
        )
        chats = whatsapp.list_chats(query="Fixture")
        self.assertEqual(
            {chat.jid for chat in chats},
            {manifest["direct_chat"], manifest["group_chat"]},
        )
        direct_chat_by_contact = whatsapp.get_direct_chat_by_contact(
            manifest["direct_chat"]
        )
        if direct_chat_by_contact is None:
            self.fail("direct chat lookup returned no chat")
        self.assertEqual(direct_chat_by_contact.jid, manifest["direct_chat"])
        self.assertEqual(
            direct_chat_by_contact.last_message, manifest["latest_content"]
        )
        direct_contact_chats = whatsapp.get_contact_chats(manifest["direct_chat"])
        self.assertEqual(
            [chat.jid for chat in direct_contact_chats],
            [manifest["direct_chat"]],
        )
        group_contact_chats = whatsapp.get_contact_chats(manifest["group_author"])
        self.assertEqual(
            [chat.jid for chat in group_contact_chats],
            [manifest["group_chat"]],
        )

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

        plain_key = "cross_language_plain_key_0001"
        ok, message, message_id = whatsapp.send_message(
            manifest["direct_chat"],
            "Cross-language outgoing text",
            idempotency_key=plain_key,
        )
        self.assertTrue(ok)
        self.assertEqual(message, "Message sent")
        if not isinstance(message_id, str):
            self.fail("plain send response is missing message_id")
        self.assertRegex(message_id, MESSAGE_ID)

        replay = whatsapp.send_message_structured(
            manifest["direct_chat"],
            "Cross-language outgoing text",
            idempotency_key=plain_key,
        )
        self.assertEqual(
            replay,
            {
                "success": True,
                "message": "Message sent",
                "status": "sent",
                "message_id": message_id,
                "approval_id": None,
            },
        )
        conflict = whatsapp.send_message_structured(
            manifest["direct_chat"],
            "Idempotency conflict probe",
            idempotency_key=plain_key,
        )
        self.assertEqual(
            conflict,
            {
                "success": False,
                "message": "Idempotency key conflict",
                "status": "rejected",
                "message_id": None,
                "approval_id": None,
            },
        )

        after_send = whatsapp.list_messages(
            chat_jid=manifest["direct_chat"], limit=50, include_context=False
        )
        self.assertIn("Cross-language outgoing text", after_send)
        self.assertNotIn("Idempotency conflict probe", after_send)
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
        failure_key = "cross_language_failure_key_0002"
        expected_failure = {
            "success": False,
            "message": "Bridge failed to confirm delivery (HTTP 502); delivery may be unknown",
            "status": "unknown_delivery",
            "message_id": None,
            "approval_id": None,
        }
        failure = whatsapp.send_message_structured(
            manifest["failure_recipient"],
            "Fake transport failure probe",
            idempotency_key=failure_key,
        )
        self.assertEqual(failure, expected_failure)
        failure_replay = whatsapp.send_message_structured(
            manifest["failure_recipient"],
            "Fake transport failure probe",
            idempotency_key=failure_key,
        )
        self.assertEqual(failure_replay, expected_failure)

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

        ok, message, media_file = whatsapp.download_media(
            manifest["media_id"], manifest["direct_chat"]
        )
        self.assertTrue(ok)
        self.assertEqual(message, "Media downloaded")
        assert isinstance(media_file, str)
        downloaded = Path(media_file)
        self.assertTrue(downloaded.is_absolute())
        self.assertTrue(downloaded.is_relative_to(Path(manifest["data_dir"])))
        self.assertEqual(
            downloaded.read_bytes(),
            manifest["media_download_content"].encode(),
        )
        self.assertEqual(downloaded.name, "fixture.jpg")
        self.assertEqual(
            whatsapp.download_media(
                manifest["missing_id"], manifest["direct_chat"]
            ),
            (False, "Message target not found", None),
        )
        self.assertEqual(
            whatsapp.download_media(
                manifest["revoked_id"], manifest["direct_chat"]
            ),
            (False, "Message target is not eligible", None),
        )
        self.assertEqual(
            whatsapp.download_media(
                manifest["media_id"], "999@s.whatsapp.net"
            ),
            (False, "Recipient is not allowed", None),
        )

        self.assertEqual(
            whatsapp.send_file(manifest["direct_chat"], manifest["media_path"]),
            (True, "Media sent"),
        )
        self.assertEqual(
            whatsapp.send_audio_message(
                manifest["direct_chat"], manifest["audio_path"]
            ),
            (True, "Media sent"),
        )
        self.assertEqual(
            whatsapp.send_file(
                manifest["direct_chat"],
                manifest["media_path"],
                caption="Cross-language media caption",
            ),
            (True, "Media sent"),
        )
        mirrored_media = whatsapp.list_messages(
            chat_jid=manifest["direct_chat"], limit=50, include_context=False
        )
        self.assertIn("Cross-language media caption", mirrored_media)
        caption_match = re.search(
            r"\[id: ([^\]]+)\].*Cross-language media caption", mirrored_media
        )
        self.assertIsNotNone(caption_match, mirrored_media)
        assert caption_match is not None
        caption_id = caption_match.group(1)
        self.assertIn(
            f"[image - Message ID: {caption_id} - Chat JID: {manifest['direct_chat']}]",
            mirrored_media,
        )
        self.assertEqual(
            whatsapp.send_audio_message(manifest["direct_chat"], "bad.ogg"),
            (False, "Unsupported or invalid media file"),
        )
        self.assertEqual(
            whatsapp.send_file(manifest["direct_chat"], "../outside.png"),
            (False, "Invalid media path"),
        )
        self.assertEqual(
            whatsapp.send_file(manifest["failure_recipient"], manifest["media_path"]),
            (
                False,
                "WhatsApp send failed; delivery may be unknown",
            ),
        )

        with requests.Session() as session:
            session.trust_env = False
            headers = {"Authorization": f"Bearer {manifest['token']}"}
            traversal = session.post(
                f"{manifest['base_url']}/send",
                json={
                    "recipient": manifest["direct_chat"],
                    "message": "Traversal probe",
                    "media_path": "../outside.png",
                },
                headers=headers,
                allow_redirects=False,
                timeout=(3, 25),
            )
            wrong_kind = session.post(
                f"{manifest['base_url']}/send",
                json={
                    "recipient": manifest["direct_chat"],
                    "message": "Audio probe",
                    "media_path": manifest["audio_path"],
                    "media_type": "image",
                },
                headers=headers,
                allow_redirects=False,
                timeout=(3, 25),
            )
            quoted_media = session.post(
                f"{manifest['base_url']}/send",
                json={
                    "recipient": manifest["direct_chat"],
                    "message": "Quoted media probe",
                    "media_path": manifest["media_path"],
                    "reply_to_message_id": manifest["direct_target_id"],
                },
                headers=headers,
                allow_redirects=False,
                timeout=(3, 25),
            )
        self.assertEqual(traversal.status_code, 400)
        self.assertIn("Invalid media path", traversal.text)
        self.assertEqual(wrong_kind.status_code, 400)
        self.assertIn("Invalid media type", wrong_kind.text)
        self.assertEqual(quoted_media.status_code, 400)
        self.assertIn(
            "Quoted replies are not supported for media sends",
            quoted_media.text,
        )

        with patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD": "",
                "WHATSAPP_MCP_ENABLE_MEDIA_SEND": "",
            },
        ):
            self.assertEqual(
                whatsapp.download_media(
                    manifest["media_id"], manifest["direct_chat"]
                ),
                (False, "Media downloads are disabled", None),
            )
            self.assertEqual(
                whatsapp.send_file(
                    manifest["direct_chat"], manifest["media_path"]
                ),
                (False, "Media sending is disabled"),
            )
            with requests.Session() as session:
                session.trust_env = False
                headers = {"Authorization": f"Bearer {manifest['token']}"}
                download = session.post(
                    f"{manifest['disabled_base_url']}/download",
                    json={
                        "message_id": manifest["media_id"],
                        "chat_jid": manifest["direct_chat"],
                    },
                    headers=headers,
                    allow_redirects=False,
                    timeout=(3, 25),
                )
                media_send = session.post(
                    f"{manifest['disabled_base_url']}/send",
                    json={
                        "recipient": manifest["direct_chat"],
                        "message": "Media probe",
                        "media_path": manifest["media_path"],
                    },
                    headers=headers,
                    allow_redirects=False,
                    timeout=(3, 25),
                )
                disallowed_media_send = session.post(
                    f"{manifest['disabled_base_url']}/send",
                    json={
                        "recipient": "999@s.whatsapp.net",
                        "message": "Media probe",
                        "media_path": manifest["media_path"],
                    },
                    headers=headers,
                    allow_redirects=False,
                    timeout=(3, 25),
                )
            self.assertEqual(download.status_code, 403)
            self.assertIn("Media downloads are disabled", download.text)
            self.assertEqual(media_send.status_code, 403)
            self.assertIn("Media sending is disabled", media_send.text)
            self.assertEqual(disallowed_media_send.status_code, 403)
            self.assertIn("Media sending is disabled", disallowed_media_send.text)

        whatsapp.WHATSAPP_API_BASE_URL = manifest["startup_base_url"]
        self.assertEqual(
            whatsapp.get_group_info(manifest["group_chat"]),
            {"success": False, "message": "Bridge rejected group info (HTTP 404)"},
        )
        whatsapp.WHATSAPP_API_BASE_URL = manifest["base_url"]

        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": "f" * 64}):
            self.assertEqual(
                whatsapp.get_group_info(manifest["group_chat"]),
                {"success": False, "message": "Bridge rejected group info (HTTP 401)"},
            )
        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": "short"}):
            self.assertEqual(
                whatsapp.get_group_info(manifest["group_chat"]),
                {"success": False, "message": "Bridge credential is not configured"},
            )
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_GROUP_INFO": "0"}):
            self.assertEqual(
                whatsapp.get_group_info(manifest["group_chat"]),
                {"success": False, "message": "Group info is disabled"},
            )
        with patch.dict(os.environ, {"WHATSAPP_MCP_ALLOWED_RECIPIENTS": manifest["direct_chat"]}):
            self.assertEqual(
                whatsapp.get_group_info(manifest["group_chat"]),
                {"success": False, "message": "Recipient is not allowed"},
            )
            self.assertEqual(
                whatsapp.get_group_info(manifest["direct_chat"]),
                {"success": False, "message": "Recipient is not allowed"},
            )

        with requests.Session() as session:
            session.trust_env = False
            base = manifest["base_url"]
            headers = {"Authorization": f"Bearer {manifest['token']}"}
            unauthenticated = session.post(
                f"{base}/group-info",
                json={"chat_jid": manifest["group_chat"]},
                allow_redirects=False,
                timeout=(3, 25),
            )
            wrong_token = session.post(
                f"{base}/group-info",
                json={"chat_jid": manifest["group_chat"]},
                headers={"Authorization": "Bearer " + "e" * 64},
                allow_redirects=False,
                timeout=(3, 25),
            )
            malformed = session.post(
                f"{base}/group-info",
                data=b"{",
                headers=headers,
                allow_redirects=False,
                timeout=(3, 25),
            )
            not_allowlisted = session.post(
                f"{base}/group-info",
                json={"chat_jid": "120363000000000099@g.us"},
                headers=headers,
                allow_redirects=False,
                timeout=(3, 25),
            )
            oversized = session.post(
                f"{base}/group-info",
                data=("{\"chat_jid\":\"" + "a" * (65 << 10) + "\"}").encode(),
                headers=headers,
                allow_redirects=False,
                timeout=(3, 25),
            )
            wrong_method = session.get(
                f"{base}/group-info",
                headers=headers,
                allow_redirects=False,
                timeout=(3, 25),
            )
        self.assertEqual(unauthenticated.status_code, 401)
        self.assertEqual(wrong_token.status_code, 401)
        self.assertEqual(malformed.status_code, 400)
        self.assertIn("Invalid request format", malformed.text)
        self.assertEqual(not_allowlisted.status_code, 403)
        self.assertIn("Recipient is not allowed", not_allowlisted.text)
        self.assertEqual(oversized.status_code, 413)
        self.assertIn("Request too large", oversized.text)
        self.assertEqual(wrong_method.status_code, 405)

        expected_group = {
            "jid": manifest["group_chat"],
            "name": manifest["group_info_name"],
            "topic": manifest["group_info_topic"],
            "owner_jid": manifest["group_info_owner_jid"],
            "created_at": manifest["group_info_created_at"],
            "participant_count": manifest["group_info_participant_count"],
            "participants": [
                {
                    "jid": manifest["group_info_admin_jid"],
                    "is_admin": True,
                    "is_super_admin": False,
                },
                {
                    "jid": manifest["group_info_super_admin_jid"],
                    "is_admin": False,
                    "is_super_admin": True,
                },
            ],
            "truncated": False,
        }
        self.assertEqual(
            whatsapp.get_group_info(manifest["group_chat"]),
            {
                "success": True,
                "message": "Group info retrieved",
                "group": expected_group,
            },
        )

        whatsapp.WHATSAPP_API_BASE_URL = manifest["startup_base_url"]
        self.assertEqual(
            whatsapp.get_profile_picture(manifest["direct_chat"]),
            {"success": False, "message": "Bridge rejected profile picture (HTTP 404)"},
        )
        whatsapp.WHATSAPP_API_BASE_URL = manifest["base_url"]
        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": "f" * 64}):
            self.assertEqual(
                whatsapp.get_profile_picture(manifest["direct_chat"]),
                {"success": False, "message": "Bridge rejected profile picture (HTTP 401)"},
            )
        with patch.dict(os.environ, {"WHATSAPP_MCP_BRIDGE_TOKEN": "short"}):
            self.assertEqual(
                whatsapp.get_profile_picture(manifest["direct_chat"]),
                {"success": False, "message": "Bridge credential is not configured"},
            )
        with patch.dict(os.environ, {"WHATSAPP_MCP_ENABLE_PROFILE_PICTURE": "0"}):
            self.assertEqual(
                whatsapp.get_profile_picture(manifest["direct_chat"]),
                {"success": False, "message": "Profile picture is disabled"},
            )
        with patch.dict(os.environ, {"WHATSAPP_MCP_ALLOWED_RECIPIENTS": manifest["group_chat"]}):
            self.assertEqual(
                whatsapp.get_profile_picture(manifest["direct_chat"]),
                {"success": False, "message": "Recipient is not allowed"},
            )
        self.assertEqual(
            whatsapp.get_profile_picture(manifest["direct_chat"]),
            {
                "success": True,
                "message": "Profile picture retrieved",
                "jid": manifest["direct_chat"],
                "has_picture": True,
                "status": "available",
                "id": manifest["profile_picture_id"],
                "type": manifest["profile_picture_type"],
                "direct_path": manifest["profile_picture_direct_path"],
            },
        )
        with requests.Session() as session:
            session.trust_env = False
            base = manifest["base_url"]
            unauthenticated = session.post(
                f"{base}/profile-picture",
                json={"jid": manifest["direct_chat"]},
                allow_redirects=False,
                timeout=(3, 25),
            )
        self.assertEqual(unauthenticated.status_code, 401)



    def test_z_captioned_media_fts_revoke_purge(self):
        """Sent caption mirror -> FTS5 search -> revoke -> derived purge."""
        manifest = self.manifest
        caption = "Wave 4 captioned media FTS needle"
        fts_path = Path(manifest["data_dir"]).parent / "wave4-fts" / "index.db"
        with patch.dict(
            os.environ, {"WHATSAPP_MCP_FTS_DB_PATH": str(fts_path)}
        ):
            self.assertEqual(
                whatsapp.send_file(
                    manifest["direct_chat"], manifest["media_path"], caption=caption
                ),
                (True, "Media sent"),
            )
            mirrored = whatsapp.list_messages(
                chat_jid=manifest["direct_chat"], limit=50, include_context=False
            )
            caption_match = re.search(
                r"\[id: ([^\]]+)\][^\n]*" + re.escape(caption), mirrored
            )
            if caption_match is None:
                self.fail(f"sent caption is missing from mirror: {mirrored}")
            assert caption_match is not None
            caption_id = caption_match.group(1)

            found = main.search_messages_fts(caption)
            self.assertIn(f"[id: {caption_id}]", found)
            self.assertIn(caption, found)

            self.assertEqual(
                whatsapp.revoke_message(manifest["direct_chat"], caption_id),
                (True, "Message revoked"),
            )
            revoked = whatsapp.get_message_context(
                caption_id, before=0, after=0, chat_jid=manifest["direct_chat"]
            )
            self.assertEqual(revoked.message.content, manifest["revoked_placeholder"])
            after_revoke = main.search_messages_fts(caption)
            self.assertNotIn(caption, after_revoke)
            self.assertNotIn(f"[id: {caption_id}]", after_revoke)
            placeholder = main.search_messages_fts(
                manifest["revoked_placeholder"], chat_jid=manifest["direct_chat"]
            )
            self.assertIn(f"[id: {caption_id}]", placeholder)

            db_path = Path(manifest["data_dir"]) / "messages.db"
            source_bytes = db_path.read_bytes()
            fts_index.purge_fts_index(fts_path)
            self.assertFalse(fts_path.exists())
            for suffix in ("-wal", "-shm", "-journal"):
                self.assertFalse(Path(str(fts_path) + suffix).exists())
            self.assertEqual(db_path.read_bytes(), source_bytes)


if __name__ == "__main__":
    unittest.main()
