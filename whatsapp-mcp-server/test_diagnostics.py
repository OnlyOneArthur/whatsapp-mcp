import contextlib
import json
import os
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from unittest import mock
from urllib.parse import parse_qs, urlsplit

import requests

import whatsapp

TOKEN = "a" * 64
APPROVAL_ID = "apr_0123456789abcdef"


class _BridgeHandler(BaseHTTPRequestHandler):
    routes: dict[str, tuple[int, bytes, dict[str, str]]] = {}
    seen: list[tuple[str, dict[str, str]]] = []

    def do_GET(self) -> None:
        self.seen.append((self.path, {k.lower(): v for k, v in self.headers.items()}))
        path = urlsplit(self.path).path
        status, body, headers = self.routes.get(path, (404, b"", {}))
        self.send_response(status)
        for key, value in headers.items():
            self.send_header(key, value)
        if "Content-Length" not in headers:
            self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if body:
            with contextlib.suppress(BrokenPipeError, ConnectionResetError):
                self.wfile.write(body)

    def log_message(self, format: str, *args: object) -> None:
        return


class DiagnosticsTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.tmp_path = Path(self._tmp.name)
        self.env_file = self.tmp_path / "bridge.env"
        _BridgeHandler.routes = {}
        _BridgeHandler.seen = []
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), _BridgeHandler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        port = self.server.server_address[1]
        self.base_url = f"http://127.0.0.1:{port}/api"
        self._patch = mock.patch.object(
            whatsapp, "WHATSAPP_API_BASE_URL", self.base_url
        )
        self._patch.start()

    def tearDown(self) -> None:
        self._patch.stop()
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)
        self._tmp.cleanup()

    def _write_policy(self, body: str, mode: int = 0o600) -> None:
        self.env_file.write_text(body, encoding="utf-8")
        os.chmod(self.env_file, mode)

    def _env(self, **extra: str) -> dict[str, str]:
        env = {"WHATSAPP_MCP_ENV_FILE": str(self.env_file)}
        env.update(extra)
        return env

    def _respond(self, path: str, status: int, body: bytes = b"", headers=None) -> None:
        _BridgeHandler.routes[path] = (status, body, headers or {})

    def test_connection_status_uses_readyz_without_token_and_bounds_network(self) -> None:
        import diagnostics

        self._respond("/readyz", 204)
        with mock.patch.dict(
            os.environ,
            {
                "HTTP_PROXY": "http://127.0.0.1:1",
                "HTTPS_PROXY": "http://127.0.0.1:1",
                "ALL_PROXY": "http://127.0.0.1:1",
            },
            clear=True,
        ):
            result = diagnostics.get_connection_status()
        self.assertEqual(result, {"reachable": True, "ready": True})
        self.assertEqual(len(_BridgeHandler.seen), 1)
        path, headers = _BridgeHandler.seen[0]
        self.assertEqual(path, "/readyz")
        self.assertNotIn("authorization", headers)

        _BridgeHandler.seen = []
        self._respond("/readyz", 503)
        with mock.patch.dict(os.environ, {}, clear=True):
            result = diagnostics.get_connection_status()
        self.assertEqual(result, {"reachable": True, "ready": False})

        _BridgeHandler.seen = []
        self._respond("/readyz", 302, headers={"Location": "/followed"})
        with mock.patch.dict(os.environ, {}, clear=True):
            result = diagnostics.get_connection_status()
        self.assertEqual(result, {"reachable": True, "ready": False})
        self.assertEqual([item[0] for item in _BridgeHandler.seen], ["/readyz"])

    def test_connection_status_handles_transport_errors_redacted(self) -> None:
        import diagnostics

        with mock.patch.dict(os.environ, {}, clear=True):
            for error in (requests.ConnectionError(TOKEN), requests.Timeout(TOKEN)):
                with mock.patch("requests.Session.get", side_effect=error) as get:
                    result = diagnostics.get_connection_status()
                self.assertEqual(result, {"reachable": False, "ready": False})
                self.assertIs(get.call_args.kwargs["allow_redirects"], False)
                self.assertIsNotNone(get.call_args.kwargs["timeout"])
                self.assertNotIn(TOKEN, repr(result))

    def test_capabilities_reports_only_enabled_local_lowercase_flags(self) -> None:
        import diagnostics

        self._write_policy(
            f"WHATSAPP_MCP_BRIDGE_TOKEN={TOKEN}\n"
            "WHATSAPP_MCP_ENABLE_TEXT_SEND=1\n"
            "WHATSAPP_MCP_ENABLE_GROUP_INFO=1\n"
            "WHATSAPP_MCP_ENABLE_REACTION_SEND=0\n"
            "WHATSAPP_MCP_ENABLE_MEDIA_SEND=true\n"
        )
        with mock.patch.dict(os.environ, self._env(), clear=True):
            result = diagnostics.get_capabilities()
        self.assertEqual(result, {"enabled": ["group_info", "text_send"]})

        self._write_policy(
            f"WHATSAPP_MCP_BRIDGE_TOKEN={TOKEN}\n"
            "WHATSAPP_MCP_ENABLE_MESSAGE_EDIT=1\n"
        )
        with mock.patch.dict(os.environ, self._env(), clear=True):
            result = diagnostics.get_capabilities()
        self.assertEqual(result, {"enabled": ["message_edit"]})

        os.chmod(self.env_file, 0o644)
        with mock.patch.dict(os.environ, self._env(), clear=True):
            result = diagnostics.get_capabilities()
        self.assertEqual(result, {"enabled": []})

    def test_capabilities_use_process_env_without_policy_file(self) -> None:
        import diagnostics

        with mock.patch.dict(
            os.environ,
            {
                "WHATSAPP_MCP_ENABLE_MARK_READ": "1",
                "WHATSAPP_MCP_ENABLE_TEXT_SEND": "1",
                "WHATSAPP_MCP_ENABLE_MEDIA_SEND": "0",
                "WHATSAPP_MCP_BRIDGE_TOKEN": TOKEN,
            },
            clear=True,
        ):
            result = diagnostics.get_capabilities()
        self.assertEqual(result, {"enabled": ["mark_read", "text_send"]})

    def test_action_status_queries_protected_endpoint_and_validates_response(self) -> None:
        import diagnostics

        self._write_policy(f"WHATSAPP_MCP_BRIDGE_TOKEN={TOKEN}\n")
        allowed = [
            "pending_approval",
            "in_progress",
            "approved",
            "denied",
            "expired",
            "failed",
            "unknown_delivery",
            "not_found",
        ]
        for status in allowed:
            _BridgeHandler.seen = []
            self._respond(
                "/api/action-status",
                200,
                json.dumps({"status": status}).encode(),
            )
            with mock.patch.dict(
                os.environ,
                self._env(
                    HTTP_PROXY="http://127.0.0.1:1",
                    HTTPS_PROXY="http://127.0.0.1:1",
                    ALL_PROXY="http://127.0.0.1:1",
                ),
                clear=True,
            ):
                result = diagnostics.get_action_status(APPROVAL_ID)
            self.assertEqual(result, {"status": status})
            self.assertEqual(len(_BridgeHandler.seen), 1)
            path, headers = _BridgeHandler.seen[0]
            parsed = urlsplit(path)
            self.assertEqual(parsed.path, "/api/action-status")
            self.assertEqual(parse_qs(parsed.query), {"id": [APPROVAL_ID]})
            self.assertEqual(headers.get("authorization"), f"Bearer {TOKEN}")

        for body in (
            json.dumps({"status": "approved", "message": "extra"}).encode(),
            json.dumps({"status": "unavailable"}).encode(),
            json.dumps({"status": "approved", "approval_id": APPROVAL_ID}).encode(),
            b'{"status":"approved","status":"denied"}',
            b"not-json",
            b"[]",
        ):
            self._respond("/api/action-status", 200, body)
            with mock.patch.dict(os.environ, self._env(), clear=True):
                self.assertEqual(
                    diagnostics.get_action_status(APPROVAL_ID),
                    {"status": "unavailable"},
                )

    def test_action_status_rejects_invalid_ids_and_missing_token_before_http(self) -> None:
        import diagnostics

        self._write_policy(f"WHATSAPP_MCP_BRIDGE_TOKEN={TOKEN}\n")
        invalid_ids = [
            "",
            "apr_0123456789abcde",
            "apr_0123456789abcdef0",
            "APR_0123456789abcdef",
            "apr_0123456789ABCDEF",
            "apr_0123456789abcdeg",
            "apr_0123456789abcdef\n",
            "../apr_0123456789abcdef",
            " apr_0123456789abcdef",
            None,
            123,
        ]
        with mock.patch.dict(os.environ, self._env(), clear=True):
            for invalid in invalid_ids:
                self.assertEqual(
                    diagnostics.get_action_status(invalid),
                    {"status": "unavailable"},
                )
        self.assertEqual(_BridgeHandler.seen, [])

        for token_body in ("", "WHATSAPP_MCP_BRIDGE_TOKEN=bad\n"):
            self._write_policy(token_body)
            with mock.patch.dict(os.environ, self._env(), clear=True):
                self.assertEqual(
                    diagnostics.get_action_status(APPROVAL_ID),
                    {"status": "unavailable"},
                )
        self.assertEqual(_BridgeHandler.seen, [])

    def test_action_status_maps_http_json_oversize_redirect_and_transport_errors(self) -> None:
        import diagnostics

        self._write_policy(f"WHATSAPP_MCP_BRIDGE_TOKEN={TOKEN}\n")
        for code in (400, 401, 403, 404, 409, 429, 500, 503):
            self._respond("/api/action-status", code, b"")
            with mock.patch.dict(os.environ, self._env(), clear=True):
                self.assertEqual(
                    diagnostics.get_action_status(APPROVAL_ID),
                    {"status": "unavailable"},
                )

        self._respond("/api/action-status", 302, headers={"Location": "/followed"})
        _BridgeHandler.seen = []
        with mock.patch.dict(os.environ, self._env(), clear=True):
            self.assertEqual(
                diagnostics.get_action_status(APPROVAL_ID),
                {"status": "unavailable"},
            )
        self.assertEqual(len(_BridgeHandler.seen), 1)

        self._respond(
            "/api/action-status",
            200,
            b'{"status":"approved"}' + b" " * 4096,
        )
        with mock.patch.dict(os.environ, self._env(), clear=True):
            self.assertEqual(
                diagnostics.get_action_status(APPROVAL_ID),
                {"status": "unavailable"},
            )

        with mock.patch.dict(os.environ, self._env(), clear=True):
            for error in (requests.ConnectionError(TOKEN), requests.Timeout(TOKEN)):
                with mock.patch("requests.Session.get", side_effect=error) as get:
                    result = diagnostics.get_action_status(APPROVAL_ID)
                self.assertEqual(result, {"status": "unavailable"})
                self.assertIs(get.call_args.kwargs["allow_redirects"], False)
                self.assertIsNotNone(get.call_args.kwargs["timeout"])
                self.assertNotIn(TOKEN, repr(result))

    def test_action_status_truncated_response_is_unavailable(self) -> None:
        import diagnostics

        self._write_policy(f"WHATSAPP_MCP_BRIDGE_TOKEN={TOKEN}\n")
        body = b'{"status":"approved"}'
        self._respond(
            "/api/action-status",
            200,
            body,
            {"Content-Length": str(len(body) + 64)},
        )
        with mock.patch.dict(os.environ, self._env(), clear=True):
            result = diagnostics.get_action_status(APPROVAL_ID)
        self.assertEqual(result, {"status": "unavailable"})


if __name__ == "__main__":
    unittest.main()
