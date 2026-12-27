import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import main as mcp_main
import whatsapp


class FakeResponse:
    def __init__(self, status_code: int, payload: object):
        self.status_code = status_code
        self._payload = payload
        self.text = ""

    def json(self):
        if isinstance(self._payload, Exception):
            raise self._payload
        return self._payload


class PolicyAndApprovalTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.tmp_path = Path(self._tmp.name)
        self.env_file = self.tmp_path / "bridge.env"
        self.token = "a" * 64
        self.allowed_jid = "628111111111@s.whatsapp.net"
        self.unlisted_jid = "628222222222@s.whatsapp.net"

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _write_policy(self, body: str, mode: int = 0o600) -> None:
        self.env_file.write_text(body, encoding="utf-8")
        os.chmod(self.env_file, mode)

    def test_live_policy_file_reloads_per_call_without_restart(self) -> None:
        self._write_policy(
            f"WHATSAPP_MCP_BRIDGE_TOKEN={self.token}\n"
            f"WHATSAPP_MCP_ENABLE_TEXT_SEND=0\n"
            f"WHATSAPP_MCP_ALLOWED_RECIPIENTS={self.allowed_jid}\n"
        )
        with mock.patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_ENV_FILE": str(self.env_file),
                # Stale process env must be ignored when env file is configured.
                "WHATSAPP_MCP_ENABLE_TEXT_SEND": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": self.allowed_jid,
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.token,
            },
            clear=False,
        ):
            ok, msg, _ = whatsapp.send_message(self.allowed_jid, "hello")
            self.assertFalse(ok)
            self.assertEqual(msg, "Text sending is disabled")

            # Flip live in file; next call succeeds without restarting process.
            self._write_policy(
                f"WHATSAPP_MCP_BRIDGE_TOKEN={self.token}\n"
                f"WHATSAPP_MCP_ENABLE_TEXT_SEND=1\n"
                f"WHATSAPP_MCP_ALLOWED_RECIPIENTS={self.allowed_jid}\n"
            )
            fake_resp = FakeResponse(200, {"success": True, "message_id": "MSG-1"})
            with mock.patch("requests.Session.post", return_value=fake_resp) as post:
                ok2, msg2, mid2 = whatsapp.send_message(self.allowed_jid, "hello")
                self.assertTrue(ok2)
                self.assertEqual(msg2, "Message sent")
                self.assertEqual(mid2, "MSG-1")
                post.assert_called_once()

    def test_insecure_or_symlink_policy_file_fails_closed(self) -> None:
        self._write_policy(
            f"WHATSAPP_MCP_BRIDGE_TOKEN={self.token}\n"
            f"WHATSAPP_MCP_ENABLE_TEXT_SEND=1\n"
            f"WHATSAPP_MCP_ALLOWED_RECIPIENTS={self.allowed_jid}\n",
            mode=0o644,
        )
        with mock.patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_ENV_FILE": str(self.env_file),
                "WHATSAPP_MCP_ENABLE_TEXT_SEND": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": self.allowed_jid,
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.token,
            },
            clear=False,
        ):
            ok, msg, _ = whatsapp.send_message(self.allowed_jid, "hello")
            self.assertFalse(ok)
            self.assertEqual(msg, "Text sending is disabled")

        # Symlink target even with 0600 target must fail closed.
        os.chmod(self.env_file, 0o600)
        link = self.tmp_path / "link.env"
        link.symlink_to(self.env_file)
        with mock.patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_ENV_FILE": str(link),
                "WHATSAPP_MCP_ENABLE_TEXT_SEND": "1",
                "WHATSAPP_MCP_ALLOWED_RECIPIENTS": self.allowed_jid,
                "WHATSAPP_MCP_BRIDGE_TOKEN": self.token,
            },
            clear=False,
        ):
            ok, msg, _ = whatsapp.send_message(self.allowed_jid, "hello")
            self.assertFalse(ok)
            self.assertEqual(msg, "Text sending is disabled")

    def test_approval_queue_returns_structured_pending_result_for_unlisted_contact(self) -> None:
        self._write_policy(
            f"WHATSAPP_MCP_BRIDGE_TOKEN={self.token}\n"
            f"WHATSAPP_MCP_ENABLE_TEXT_SEND=1\n"
            f"WHATSAPP_MCP_ENABLE_REACTION_SEND=1\n"
            f"WHATSAPP_MCP_ENABLE_MESSAGE_EDIT=1\n"
            f"WHATSAPP_MCP_ENABLE_MEDIA_DOWNLOAD=1\n"
            f"WHATSAPP_MCP_ENABLE_GROUP_INFO=1\n"
            f"WHATSAPP_MCP_APPROVAL_QUEUE=1\n"
            f"WHATSAPP_MCP_ALLOWED_RECIPIENTS={self.allowed_jid}\n"
        )
        approval_id = "apr_0123456789abcdef"
        pending_resp = FakeResponse(
            202,
            {
                "success": False,
                "status": "pending_approval",
                "approval_id": approval_id,
                "message": "untrusted bridge text should not be echoed verbatim",
            },
        )
        with mock.patch.dict(
            os.environ,
            {"WHATSAPP_MCP_ENV_FILE": str(self.env_file)},
            clear=False,
        ):
            with mock.patch("requests.Session.post", return_value=pending_resp):
                res = mcp_main.send_message(self.unlisted_jid, "draft message")
                self.assertFalse(res["success"])
                self.assertEqual(res["status"], "pending_approval")
                self.assertEqual(res["approval_id"], approval_id)
                self.assertTrue(res["message"].startswith(f"Pending approval ({approval_id})"))
                self.assertIn(f"whatsapp-ops approve {approval_id}", res["message"])
                self.assertNotIn("untrusted bridge text", res["message"])

                react_res = mcp_main.send_reaction(self.unlisted_jid, "MSG-1", "👍")
                self.assertFalse(react_res["success"])
                self.assertTrue(react_res["message"].startswith(f"Pending approval ({approval_id})"))

                edit_res = mcp_main.edit_message(self.unlisted_jid, "MSG-1", "updated")
                self.assertFalse(edit_res["success"])
                self.assertTrue(edit_res["message"].startswith(f"Pending approval ({approval_id})"))

                dl_res = mcp_main.download_media("MSG-1", self.unlisted_jid)
                self.assertFalse(dl_res["success"])
                self.assertTrue(dl_res["message"].startswith(f"Pending approval ({approval_id})"))

            # Group info does NOT use approval queue; must stay strictly allowlisted.
            with mock.patch("requests.Session.post") as post:
                grp = mcp_main.get_group_info("120363000000000001@g.us")
                self.assertFalse(grp["success"])
                self.assertEqual(grp["message"], "Recipient is not allowed")
                post.assert_not_called()

    def test_mention_all_requires_group_and_keeps_policy_and_approval_behavior(self) -> None:
        allowed_group = "120363000000000001@g.us"
        unlisted_group = "120363000000000002@g.us"
        self._write_policy(
            f"WHATSAPP_MCP_BRIDGE_TOKEN={self.token}\n"
            f"WHATSAPP_MCP_ENABLE_TEXT_SEND=0\n"
            f"WHATSAPP_MCP_APPROVAL_QUEUE=1\n"
            f"WHATSAPP_MCP_ALLOWED_RECIPIENTS={allowed_group}\n"
        )
        with mock.patch.dict(
            os.environ, {"WHATSAPP_MCP_ENV_FILE": str(self.env_file)}, clear=False
        ):
            with mock.patch("requests.Session.post") as post:
                ok, msg, mid = whatsapp.send_message(
                    allowed_group, "@all hello", mention_all=True
                )
                self.assertEqual((ok, msg, mid), (False, "Text sending is disabled", None))
                post.assert_not_called()

            self._write_policy(
                f"WHATSAPP_MCP_BRIDGE_TOKEN={self.token}\n"
                f"WHATSAPP_MCP_ENABLE_TEXT_SEND=1\n"
                f"WHATSAPP_MCP_APPROVAL_QUEUE=1\n"
                f"WHATSAPP_MCP_ALLOWED_RECIPIENTS={allowed_group}\n"
            )
            approval_id = "apr_0123456789abcdef"
            pending_resp = FakeResponse(
                202,
                {
                    "success": False,
                    "status": "pending_approval",
                    "approval_id": approval_id,
                },
            )
            with mock.patch("requests.Session.post", return_value=pending_resp) as post:
                queued = mcp_main.send_message(
                    unlisted_group, "@all hello", mention_all=True
                )
                self.assertFalse(queued["success"])
                self.assertEqual(queued["status"], "pending_approval")
                self.assertEqual(queued["approval_id"], approval_id)
                self.assertTrue(
                    queued["message"].startswith(f"Pending approval ({approval_id})")
                )
                assert post.call_args.kwargs["json"] == {
                    "recipient": unlisted_group,
                    "message": "@all hello",
                    "mention_all": True,
                }

            # A non-group mention-all is refused before the approval queue or HTTP.
            with mock.patch("requests.Session.post") as post:
                direct = mcp_main.send_message(
                    self.unlisted_jid, "@all hello", mention_all=True
                )
                self.assertEqual(
                    direct,
                    {
                        "success": False,
                        "message": "Mention-all requires a group recipient",
                        "status": "rejected",
                    },
                )
                post.assert_not_called()

            success_resp = FakeResponse(200, {"success": True, "message_id": "MSG-1"})
            with mock.patch("requests.Session.post", return_value=success_resp) as post:
                ok, msg, mid = whatsapp.send_message(
                    allowed_group, "@all hello", mention_all=True
                )
                self.assertEqual((ok, msg, mid), (True, "Message sent", "MSG-1"))
                assert post.call_args.kwargs["json"] == {
                    "recipient": allowed_group,
                    "message": "@all hello",
                    "mention_all": True,
                }

    def test_429_and_malformed_202_handled_safely(self) -> None:
        self._write_policy(
            f"WHATSAPP_MCP_BRIDGE_TOKEN={self.token}\n"
            f"WHATSAPP_MCP_ENABLE_TEXT_SEND=1\n"
            f"WHATSAPP_MCP_APPROVAL_QUEUE=1\n"
        )
        with mock.patch.dict(
            os.environ, {"WHATSAPP_MCP_ENV_FILE": str(self.env_file)}, clear=False
        ):
            with mock.patch(
                "requests.Session.post", return_value=FakeResponse(429, {"success": False})
            ):
                ok, msg, _ = whatsapp.send_message(self.unlisted_jid, "hi")
                self.assertFalse(ok)
                self.assertEqual(msg, "Too many pending approvals")

            with mock.patch(
                "requests.Session.post",
                return_value=FakeResponse(
                    202,
                    {"success": False, "status": "pending_approval", "approval_id": "../evil"},
                ),
            ):
                res = mcp_main.send_message(self.unlisted_jid, "hi")
                self.assertFalse(res["success"])
                self.assertEqual(res["status"], "unknown_delivery")
                self.assertNotIn("Pending approval", res["message"])
                self.assertNotIn("../evil", res["message"])

    def test_mcp_send_message_outcome_status_and_approval_id(self) -> None:
        self._write_policy(
            f"WHATSAPP_MCP_BRIDGE_TOKEN={self.token}\n"
            f"WHATSAPP_MCP_ENABLE_TEXT_SEND=1\n"
            f"WHATSAPP_MCP_ALLOWED_RECIPIENTS={self.allowed_jid}\n"
        )
        with mock.patch.dict(
            os.environ, {"WHATSAPP_MCP_ENV_FILE": str(self.env_file)}, clear=False
        ):
            with mock.patch(
                "requests.Session.post",
                return_value=FakeResponse(
                    200, {"success": True, "message_id": "MSG-1"}
                ),
            ) as post:
                sent = mcp_main.send_message(
                    self.allowed_jid,
                    "hello",
                    idempotency_key="idem_key_1234567890",
                )
                self.assertEqual(
                    sent,
                    {
                        "success": True,
                        "message": "Message sent",
                        "status": "sent",
                        "message_id": "MSG-1",
                    },
                )
                self.assertEqual(
                    post.call_args.kwargs["headers"]["Idempotency-Key"],
                    "idem_key_1234567890",
                )
            with mock.patch(
                "requests.Session.post",
                return_value=FakeResponse(
                    409, {"status": "in_progress", "success": False}
                ),
            ):
                in_progress = mcp_main.send_message(
                    self.allowed_jid,
                    "hello",
                    idempotency_key="idem_key_1234567890",
                )
                self.assertFalse(in_progress["success"])
                self.assertEqual(in_progress["status"], "in_progress")
                self.assertNotIn("approval_id", in_progress)


if __name__ == "__main__":
    unittest.main()
