#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Offline unit tests for local-harness/mcp_bridge.py and local_agent_cli.py."""

from __future__ import annotations

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import pathlib
import sys
import threading
import unittest

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))

import local_agent_cli  # noqa: E402
import mcp_bridge  # noqa: E402


class TestLocalHarness(unittest.TestCase):
    def test_derive_actor_id_deterministic(self) -> None:
        a1 = mcp_bridge.derive_actor_id("xplane-topo2", "sess-abc")
        a2 = mcp_bridge.derive_actor_id("xplane-topo2", "sess-abc")
        a3 = mcp_bridge.derive_actor_id("xplane-topo2", "sess-xyz")
        self.assertEqual(a1, a2)
        self.assertNotEqual(a1, a3)
        self.assertTrue(a1.startswith("xplane-topo2/agent-"))

    def test_clean_assistant_text_strips_think_blocks(self) -> None:
        raw = "<think>reasoning step\nline 2</think>\nFinal answer"
        self.assertEqual(local_agent_cli.clean_assistant_text(raw), "Final answer")
        self.assertEqual(local_agent_cli.clean_assistant_text(None), "")

    def test_mcp_jsonrpc_lifecycle_and_gateway_forwarding(self) -> None:
        captured: list[dict[str, object]] = []

        class _GatewayHandler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                return

            def do_POST(self) -> None:  # noqa: N802
                if self.path != "/v1/tools/execute":
                    self.send_response(404)
                    self.end_headers()
                    return
                length = int(self.headers.get("Content-Length") or "0")
                payload = json.loads(self.rfile.read(length).decode("utf-8"))
                captured.append(
                    {
                        "payload": payload,
                        "session_id": self.headers.get("X-Agent-Session-Id"),
                        "actor_id": self.headers.get("Ate-Target-Actor"),
                    }
                )
                body = json.dumps(
                    {
                        "request_id": "req-1",
                        "route_target": "substrate-actor",
                        "actor_id": payload["actor_id"],
                        "stateful": True,
                        "exec_duration_ms": 12.5,
                        "wake_wait_ms": 4.2,
                        "output": "Linux gvisor-actor",
                    }
                ).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        srv = ThreadingHTTPServer(("127.0.0.1", 0), _GatewayHandler)
        port = srv.server_address[1]
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        try:
            bridge = mcp_bridge.Topo2MCPBridge(
                tool_gateway_url=f"http://127.0.0.1:{port}",
                session_id="sess-test-1",
                actor_id="",
                atespace="xplane-topo2",
                timeout_s=5.0,
                canonical_names=True,
            )

            init_resp = bridge.handle_jsonrpc({"jsonrpc": "2.0", "id": 1, "method": "initialize"})
            assert init_resp is not None
            self.assertEqual(init_resp["result"]["protocolVersion"], mcp_bridge.PROTOCOL_VERSION)

            self.assertIsNone(
                bridge.handle_jsonrpc({"jsonrpc": "2.0", "method": "notifications/initialized"})
            )

            tools_resp = bridge.handle_jsonrpc({"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
            assert tools_resp is not None
            names = [tool["name"] for tool in tools_resp["result"]["tools"]]
            self.assertEqual(names, ["Bash", "Read", "WebSearch"])

            call_resp = bridge.handle_jsonrpc(
                {
                    "jsonrpc": "2.0",
                    "id": 3,
                    "method": "tools/call",
                    "params": {"name": "Bash", "arguments": {"command": "uname -a"}},
                }
            )
            assert call_resp is not None
            self.assertFalse(call_resp["result"]["isError"])
            self.assertEqual(
                call_resp["result"]["structuredContent"]["output"], "Linux gvisor-actor"
            )
            self.assertEqual(len(captured), 1)
            self.assertEqual(captured[0]["session_id"], "sess-test-1")

            bad_resp = bridge.handle_jsonrpc(
                {
                    "jsonrpc": "2.0",
                    "id": 4,
                    "method": "tools/call",
                    "params": {"name": "UnknownTool", "arguments": {}},
                }
            )
            assert bad_resp is not None
            self.assertTrue(bad_resp["result"]["isError"])
        finally:
            srv.shutdown()
            srv.server_close()


if __name__ == "__main__":
    unittest.main()
