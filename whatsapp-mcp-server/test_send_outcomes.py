import os
import unittest
from typing import Any, cast
from unittest import mock

import requests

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


class SendOutcomeTests(unittest.TestCase):
    def setUp(self) -> None:
        self.token = "a" * 64
        self.recipient = "100@g.us"
        self.env = {
            "WHATSAPP_MCP_ENV_FILE": "",
            "WHATSAPP_MCP_BRIDGE_TOKEN": self.token,
            "WHATSAPP_MCP_ENABLE_TEXT_SEND": "1",
            "WHATSAPP_MCP_ALLOWED_RECIPIENTS": self.recipient,
        }

    def _structured(self, *args, **kwargs):
        with mock.patch.dict(os.environ, self.env, clear=False):
            return whatsapp.send_message_structured(*args, **kwargs)

    def test_sent_result_and_idempotency_header_without_retry(self) -> None:
        key = "idem_key_1234567890"
        response = FakeResponse(200, {"success": True, "message_id": "MSG-1"})
        with mock.patch("requests.Session.post", return_value=response) as post:
            result = self._structured(
                self.recipient, "Fixture", idempotency_key=key
            )
            self.assertEqual(
                result,
                {
                    "success": True,
                    "message": "Message sent",
                    "status": "sent",
                    "message_id": "MSG-1",
                    "approval_id": None,
                },
            )
            post.assert_called_once()
            kwargs = post.call_args.kwargs
            self.assertEqual(
                kwargs["headers"],
                {
                    "Authorization": f"Bearer {self.token}",
                    "Idempotency-Key": key,
                },
            )
            self.assertEqual(
                kwargs["json"], {"recipient": self.recipient, "message": "Fixture"}
            )
            self.assertFalse(kwargs["allow_redirects"])

        with mock.patch("requests.Session.post", return_value=response) as post:
            result = self._structured(self.recipient, "Fixture")
            self.assertEqual(result["status"], "sent")
            self.assertEqual(
                post.call_args.kwargs["headers"],
                {"Authorization": f"Bearer {self.token}"},
            )

    def test_invalid_idempotency_keys_rejected_before_http(self) -> None:
        with mock.patch("requests.Session.post") as post:
            for key in ("a" * 15, "a" * 65, "bad key 12345678", "short"):
                result = self._structured(
                    self.recipient, "Fixture", idempotency_key=key
                )
                self.assertFalse(result["success"])
                self.assertEqual(result["status"], "rejected")
                self.assertEqual(result["message"], "Invalid idempotency key")
            post.assert_not_called()

        with mock.patch.dict(os.environ, self.env, clear=False):
            self.assertEqual(
                whatsapp.send_message(
                    self.recipient, "Fixture", idempotency_key="short"
                ),
                (False, "Invalid idempotency key", None),
            )

    def test_pending_approval_requires_valid_structured_approval_id(self) -> None:
        approval_id = "apr_0123456789abcdef"
        response = FakeResponse(
            202,
            {
                "success": False,
                "status": "pending_approval",
                "approval_id": approval_id,
                "message": "untrusted prose apr_ffffffffffffffff",
            },
        )
        with mock.patch("requests.Session.post", return_value=response) as post:
            result = self._structured(self.recipient, "Fixture")
            self.assertFalse(result["success"])
            self.assertEqual(result["status"], "pending_approval")
            self.assertEqual(result["approval_id"], approval_id)
            self.assertEqual(result["message_id"], None)
            self.assertEqual(
                result["message"],
                f"Pending approval ({approval_id}). "
                f"Run: whatsapp-ops approve {approval_id} (or add --allow to trust this contact)",
            )
            self.assertNotIn("untrusted prose", result["message"])
            self.assertEqual(post.call_count, 1)

        for payload in (
            {"success": False, "status": "pending_approval", "approval_id": "../evil"},
            {"success": False, "status": "pending_approval", "approval_id": "apr_ABCDEF0123456789"},
            {"success": False, "status": "approved", "approval_id": approval_id},
            {"success": False, "message": f"Pending approval ({approval_id})"},
            ValueError("invalid json"),
        ):
            with mock.patch(
                "requests.Session.post", return_value=FakeResponse(202, payload)
            ) as post:
                result = self._structured(self.recipient, "Fixture")
                self.assertFalse(result["success"])
                self.assertEqual(result["status"], "unknown_delivery")
                self.assertIsNone(result["approval_id"])
                self.assertNotIn("Pending approval", result["message"])
                self.assertNotIn("../evil", result["message"])
                self.assertEqual(post.call_count, 1)

    def test_timeout_and_transport_failure_are_unknown_without_retry(self) -> None:
        for failure in (requests.Timeout("fixture"), requests.ConnectionError("fixture")):
            with mock.patch(
                "requests.Session.post", side_effect=failure
            ) as post:
                result = self._structured(
                    self.recipient, "Fixture", idempotency_key="idem_key_1234567890"
                )
                self.assertFalse(result["success"])
                self.assertEqual(result["status"], "unknown_delivery")
                self.assertEqual(
                    result["message"],
                    "Bridge request failed; delivery may be unknown",
                )
                self.assertEqual(post.call_count, 1)

    def test_malformed_or_failed_200_is_unknown_delivery(self) -> None:
        for payload in (
            ValueError("invalid json"),
            {"success": False},
            {"success": "true"},
            ["not", "a", "dict"],
        ):
            with mock.patch(
                "requests.Session.post", return_value=FakeResponse(200, payload)
            ) as post:
                result = self._structured(self.recipient, "Fixture")
                self.assertFalse(result["success"])
                self.assertEqual(result["status"], "unknown_delivery")
                self.assertIsNone(result["message_id"])
                self.assertEqual(post.call_count, 1)

        with mock.patch(
            "requests.Session.post", return_value=FakeResponse(500, {"success": False})
        ):
            result = self._structured(self.recipient, "Fixture")
            self.assertEqual(result["status"], "unknown_delivery")
        with mock.patch(
            "requests.Session.post",
            return_value=FakeResponse(502, {"success": False, "message": "Not connected to WhatsApp"}),
        ):
            result = self._structured(self.recipient, "Fixture")
            self.assertEqual(result["status"], "rejected")
            self.assertEqual(result["message"], "Not connected to WhatsApp")

    def test_idempotency_conflict_in_progress_and_capacity(self) -> None:
        for payload, expected_status, expected_message in (
            (
                {"status": "in_progress", "success": False},
                "in_progress",
                "Message send is already in progress",
            ),
            (
                {"status": "idempotency_conflict", "success": False},
                "rejected",
                "Idempotency key conflict",
            ),
        ):
            with mock.patch(
                "requests.Session.post", return_value=FakeResponse(409, payload)
            ) as post:
                result = self._structured(
                    self.recipient, "Fixture", idempotency_key="idem_key_1234567890"
                )
                self.assertFalse(result["success"])
                self.assertEqual(result["status"], expected_status)
                self.assertEqual(result["message"], expected_message)
                self.assertIsNone(result["message_id"])
                self.assertEqual(post.call_count, 1)

        with mock.patch(
            "requests.Session.post",
            return_value=FakeResponse(429, {"status": "idempotency_full"}),
        ) as post:
            result = self._structured(
                self.recipient, "Fixture", idempotency_key="idem_key_1234567890"
            )
            self.assertFalse(result["success"])
            self.assertEqual(result["status"], "rejected")
            self.assertEqual(result["message"], "Idempotency capacity is full")
            self.assertEqual(post.call_count, 1)

        with mock.patch(
            "requests.Session.post", return_value=FakeResponse(429, {"success": False})
        ):
            result = self._structured(self.recipient, "Fixture")
            self.assertEqual(result["status"], "rejected")
            self.assertEqual(result["message"], "Too many pending approvals")

        with mock.patch(
            "requests.Session.post",
            return_value=FakeResponse(
                409,
                {"success": False, "message": "Group mention target is not available"},
            ),
        ):
            result = self._structured(
                self.recipient, "Fixture @all", mention_all=True
            )
            self.assertEqual(result["status"], "rejected")
            self.assertEqual(result["message"], "Group mention target is not available")

        with mock.patch(
            "requests.Session.post", return_value=FakeResponse(409, {"success": False})
        ):
            result = self._structured(
                self.recipient, "Fixture", reply_to_message_id="fixture-message"
            )
            self.assertEqual(result["status"], "rejected")
            self.assertEqual(result["message"], "Reply target is not eligible")

    def test_local_policy_and_http_rejections_are_rejected(self) -> None:
        response = FakeResponse(400, {"success": False})
        with mock.patch("requests.Session.post", return_value=response) as post:
            result = self._structured(self.recipient, "Fixture")
            self.assertEqual(result["status"], "rejected")
            self.assertEqual(result["message"], "Bridge rejected the send (HTTP 400)")
            self.assertEqual(post.call_count, 1)

        with mock.patch("requests.Session.post", return_value=FakeResponse(404, {})):
            result = self._structured(
                self.recipient, "Fixture", reply_to_message_id="fixture-message"
            )
            self.assertEqual(result["status"], "rejected")
            self.assertEqual(result["message"], "Reply target not found")

        cases = (
            ({"WHATSAPP_MCP_ENABLE_TEXT_SEND": "0"}, "Text sending is disabled"),
            ({"WHATSAPP_MCP_ALLOWED_RECIPIENTS": "200@g.us"}, "Recipient is not allowed"),
            ({"WHATSAPP_MCP_BRIDGE_TOKEN": ""}, "Bridge credential is not configured"),
        )
        with mock.patch("requests.Session.post") as post:
            for overrides, message in cases:
                with mock.patch.dict(
                    os.environ, {**self.env, **overrides}, clear=False
                ):
                    result = whatsapp.send_message_structured(self.recipient, "Fixture")
                    self.assertFalse(result["success"])
                    self.assertEqual(result["status"], "rejected")
                    self.assertEqual(result["message"], message)
            with mock.patch.dict(os.environ, self.env, clear=False):
                self.assertEqual(
                    whatsapp.send_message_structured(self.recipient, "  ")["message"],
                    "Message is required",
                )
                self.assertEqual(
                    whatsapp.send_message_structured(
                        self.recipient, "Fixture", reply_to_message_id="bad\x00"
                    )["message"],
                    "Invalid reply target",
                )
                self.assertEqual(
                    whatsapp.send_message_structured(
                        "200@s.whatsapp.net", "Fixture @all", mention_all=True
                    )["message"],
                    "Mention-all requires a group recipient",
                )
                self.assertEqual(
                    whatsapp.send_message_structured(
                        self.recipient, "Fixture", mention_all=cast(Any, 1)
                    )["message"],
                    "Invalid mention-all flag",
                )
            post.assert_not_called()

    def test_tuple_wrapper_preserves_existing_contract(self) -> None:
        with mock.patch.dict(os.environ, self.env, clear=False):
            with mock.patch(
                "requests.Session.post",
                return_value=FakeResponse(
                    200, {"success": True, "message_id": "MSG-1"}
                ),
            ):
                self.assertEqual(
                    whatsapp.send_message(self.recipient, "Fixture"),
                    (True, "Message sent", "MSG-1"),
                )
            approval_id = "apr_0123456789abcdef"
            with mock.patch(
                "requests.Session.post",
                return_value=FakeResponse(
                    202,
                    {
                        "success": False,
                        "status": "pending_approval",
                        "approval_id": approval_id,
                    },
                ),
            ):
                ok, pending_message, pending_id = whatsapp.send_message(
                    self.recipient, "Fixture"
                )
                self.assertFalse(ok)
                self.assertTrue(
                    pending_message.startswith(f"Pending approval ({approval_id})")
                )
                self.assertIsNone(pending_id)
            with mock.patch(
                "requests.Session.post",
                return_value=FakeResponse(200, {"success": False}),
            ):
                self.assertEqual(
                    whatsapp.send_message(self.recipient, "Fixture"),
                    (
                        False,
                        "Bridge did not confirm the send; delivery may be unknown",
                        None,
                    ),
                )
            with mock.patch(
                "requests.Session.post", return_value=FakeResponse(200, {"success": True})
            ):
                self.assertEqual(
                    whatsapp.send_message(self.recipient, "Fixture"),
                    (True, "Message sent", None),
                )


if __name__ == "__main__":
    unittest.main()
