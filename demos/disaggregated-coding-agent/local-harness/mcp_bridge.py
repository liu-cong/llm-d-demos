#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Zero-dependency local MCP bridge for Topology 2 (xplane -> gVisor actors).

Speaks standard MCP JSON-RPC 2.0 (protocolVersion 2024-11-05) over stdio
(default, for OpenCode, Codex CLI, and Claude Code) or Streamable HTTP
(--http 127.0.0.1:18090) and forwards tool calls over kubectl port-forward to
topo2-chat-gateway -> xplane.xplane-topo2.svc:8080/v1/tools/execute (or directly
to xplane when running inside a cluster/VPC with a reachable callback URL).

Zero mocks or stubs: every tool call executes inside a live Agent Substrate
gVisor actor (topo2-exec-actor) or topo2-stateless-pool pod and fails hard on
upstream errors.
"""

from __future__ import annotations

import argparse
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import sys
import threading
import time
from typing import Any
from urllib import error as urllib_error
from urllib import parse as urllib_parse
from urllib import request as urllib_request
import uuid

PROTOCOL_VERSION = "2024-11-05"
SERVER_INFO = {
    "name": "xplane-topo2-mcp-bridge",
    "version": "1.0.0",
}

TOOL_ALIAS_TO_CANONICAL = {
    "run_sandbox_shell": "Bash",
    "read_sandbox_file": "Read",
    "write_sandbox_file": "Write",
    "web_search_stateless": "WebSearch",
    "bash": "Bash",
    "read": "Read",
    "write": "Write",
    "websearch": "WebSearch",
}


def derive_actor_id(atespace: str, session_id: str) -> str:
    digest = hashlib.sha256(session_id.encode("utf-8")).hexdigest()[:8]
    return f"{atespace}/agent-{digest}"


def build_tool_schemas(canonical_names: bool) -> list[dict[str, Any]]:
    shell_name = "Bash" if canonical_names else "run_sandbox_shell"
    read_name = "Read" if canonical_names else "read_sandbox_file"
    search_name = "WebSearch" if canonical_names else "web_search_stateless"
    return [
        {
            "name": shell_name,
            "description": (
                "Execute a shell command inside the remote gVisor sandbox actor "
                "(/workspace) on GKE via xplane /v1/tools/execute."
            ),
            "inputSchema": {
                "type": "object",
                "properties": {
                    "command": {
                        "type": "string",
                        "description": "Shell command to execute inside the gVisor sandbox.",
                    }
                },
                "required": ["command"],
                "additionalProperties": False,
            },
        },
        {
            "name": read_name,
            "description": (
                "Read a file from /workspace inside the remote gVisor sandbox "
                "actor on GKE via xplane /v1/tools/execute."
            ),
            "inputSchema": {
                "type": "object",
                "properties": {
                    "path": {
                        "type": "string",
                        "description": "Relative or /workspace file path to read.",
                    }
                },
                "required": ["path"],
                "additionalProperties": False,
            },
        },
        {
            "name": search_name,
            "description": (
                "Run a stateless documentation search on topo2-stateless-pool via "
                "xplane O3 stateless routing without waking the gVisor actor."
            ),
            "inputSchema": {
                "type": "object",
                "properties": {
                    "query": {
                        "type": "string",
                        "description": "Technical search query.",
                    }
                },
                "required": ["query"],
                "additionalProperties": False,
            },
        },
    ]


class _DirectCallbackHub:
    """In-process callback listener used only in --direct-xplane-url mode."""

    def __init__(self, bind_host: str, bind_port: int) -> None:
        self._lock = threading.Lock()
        self._events: dict[str, threading.Event] = {}
        self._results: dict[str, dict[str, Any]] = {}
        hub = self

        class _Handler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                return

            def do_POST(self) -> None:  # noqa: N802
                parsed = urllib_parse.urlparse(self.path)
                if parsed.path != "/callbacks/tool":
                    self.send_response(404)
                    self.end_headers()
                    return
                length = int(self.headers.get("Content-Length") or "0")
                raw = self.rfile.read(min(length, 4 * 1024 * 1024))
                payload = json.loads(raw.decode("utf-8"))
                qs = urllib_parse.parse_qs(parsed.query)
                req_id = (qs.get("req_id") or [""])[0].strip() or str(
                    payload.get("request_id") or ""
                )
                hub.deliver(req_id, payload)
                body = b'{"ok":true}'
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        self._server = ThreadingHTTPServer((bind_host, bind_port), _Handler)
        self._server.daemon_threads = True
        self._thread = threading.Thread(
            target=self._server.serve_forever, name="xplane-direct-cb", daemon=True
        )
        self._thread.start()

    def register(self, req_id: str) -> threading.Event:
        ev = threading.Event()
        with self._lock:
            self._events[req_id] = ev
        return ev

    def deliver(self, req_id: str, payload: dict[str, Any]) -> None:
        with self._lock:
            self._results[req_id] = payload
            ev = self._events.get(req_id)
        if ev is not None:
            ev.set()

    def pop(self, req_id: str) -> dict[str, Any] | None:
        with self._lock:
            self._events.pop(req_id, None)
            return self._results.pop(req_id, None)


class Topo2MCPBridge:
    """Forwards MCP tools/call requests to live xplane Topology 2 execution."""

    def __init__(
        self,
        *,
        tool_gateway_url: str,
        session_id: str,
        actor_id: str,
        atespace: str,
        timeout_s: float,
        canonical_names: bool,
        direct_xplane_url: str = "",
        callback_base_url: str = "",
        callback_bind: str = "0.0.0.0:18099",
    ) -> None:
        self.tool_gateway_url = tool_gateway_url.rstrip("/")
        self.direct_xplane_url = direct_xplane_url.rstrip("/")
        self.callback_base_url = callback_base_url.rstrip("/")
        self.session_id = session_id
        self.atespace = atespace
        self.actor_id = actor_id or derive_actor_id(atespace, session_id)
        self.timeout_s = timeout_s
        self.canonical_names = canonical_names
        self._turn_lock = threading.Lock()
        self._turn_index = 0
        self._cb_hub: _DirectCallbackHub | None = None
        if self.direct_xplane_url:
            if not self.callback_base_url:
                raise ValueError(
                    "--callback-base-url is required when --direct-xplane-url is set"
                )
            host, port_s = callback_bind.rsplit(":", 1)
            self._cb_hub = _DirectCallbackHub(host, int(port_s))

    def _next_turn_index(self) -> int:
        with self._turn_lock:
            self._turn_index += 1
            return self._turn_index

    def _post_json(
        self, url: str, payload: dict[str, Any], headers: dict[str, str]
    ) -> tuple[int, dict[str, Any]]:
        data = json.dumps(payload).encode("utf-8")
        req = urllib_request.Request(
            url,
            data=data,
            headers={"Content-Type": "application/json", **headers},
            method="POST",
        )
        try:
            with urllib_request.urlopen(req, timeout=self.timeout_s) as resp:
                raw = resp.read().decode("utf-8")
                return resp.status, json.loads(raw) if raw.strip() else {}
        except urllib_error.HTTPError as exc:
            err_body = exc.read().decode("utf-8", errors="replace").strip()
            raise RuntimeError(
                f"POST {url} failed with HTTP {exc.code}: {err_body[:400]}"
            ) from exc
        except urllib_error.URLError as exc:
            raise RuntimeError(f"POST {url} connection failed: {exc.reason}") from exc

    def execute_remote_tool(
        self, tool_name: str, arguments: dict[str, Any]
    ) -> dict[str, Any]:
        canonical = TOOL_ALIAS_TO_CANONICAL.get(tool_name.strip().lower())
        if not canonical:
            raise ValueError(f"unsupported tool {tool_name!r}")
        if not isinstance(arguments, dict):
            raise ValueError("tool arguments must be a JSON object")

        turn_index = self._next_turn_index()
        headers = {
            "X-Agent-Session-Id": self.session_id,
            "Ate-Target-Actor": self.actor_id,
            "X-Actor-Role": "tool-executor",
        }
        t0 = time.monotonic()

        if self.direct_xplane_url:
            assert self._cb_hub is not None
            req_id = f"mcp-{canonical.lower()}-{uuid.uuid4().hex[:10]}"
            ev = self._cb_hub.register(req_id)
            payload = {
                "request_id": req_id,
                "session_id": self.session_id,
                "actor_id": self.actor_id,
                "actor_role": "tool-executor",
                "turn_index": turn_index,
                "tool_name": canonical,
                "args_json": json.dumps(arguments),
                "callback_url": (
                    f"{self.callback_base_url}/callbacks/tool?req_id={req_id}"
                ),
            }
            status, ack = self._post_json(
                f"{self.direct_xplane_url}/v1/tools/execute", payload, headers
            )
            if status != 202:
                self._cb_hub.pop(req_id)
                raise RuntimeError(
                    f"xplane /v1/tools/execute returned HTTP {status}: {ack}"
                )
            if not ev.wait(timeout=self.timeout_s):
                self._cb_hub.pop(req_id)
                raise TimeoutError(
                    f"timed out after {self.timeout_s:.1f}s waiting for xplane callback {req_id}"
                )
            result = self._cb_hub.pop(req_id)
            if result is None:
                raise RuntimeError(f"missing callback payload for {req_id}")
        else:
            payload = {
                "session_id": self.session_id,
                "actor_id": self.actor_id,
                "turn_index": turn_index,
                "tool_name": tool_name,
                "args_json": json.dumps(arguments),
            }
            status, result = self._post_json(
                f"{self.tool_gateway_url}/v1/tools/execute", payload, headers
            )
            if status != 200:
                raise RuntimeError(
                    f"tool-gateway /v1/tools/execute returned HTTP {status}: {result}"
                )

        result["bridge_wall_ms"] = round((time.monotonic() - t0) * 1000.0, 2)
        result["mcp_tool_name"] = tool_name
        return result

    def handle_jsonrpc(self, msg: dict[str, Any]) -> dict[str, Any] | None:
        req_id = msg.get("id")
        method = str(msg.get("method") or "")
        params = msg.get("params") or {}

        # Notifications have no id and expect no response.
        if method.startswith("notifications/"):
            return None

        if method == "initialize":
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "protocolVersion": PROTOCOL_VERSION,
                    "capabilities": {"tools": {"listChanged": False}},
                    "serverInfo": SERVER_INFO,
                },
            }

        if method == "ping":
            return {"jsonrpc": "2.0", "id": req_id, "result": {}}

        if method == "tools/list":
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {"tools": build_tool_schemas(self.canonical_names)},
            }

        if method == "tools/call":
            name = str(params.get("name") or "").strip()
            arguments = params.get("arguments") or {}
            try:
                res = self.execute_remote_tool(name, arguments)
            except Exception as exc:
                return {
                    "jsonrpc": "2.0",
                    "id": req_id,
                    "result": {
                        "content": [{"type": "text", "text": f"ERROR: {exc}"}],
                        "isError": True,
                    },
                }

            err_msg = str(res.get("error_message") or "").strip()
            text_body = json.dumps(res, indent=2)
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "content": [{"type": "text", "text": text_body}],
                    "structuredContent": res,
                    "isError": bool(err_msg),
                },
            }

        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "error": {
                "code": -32601,
                "message": f"Method not found: {method}",
            },
        }


def run_stdio(bridge: Topo2MCPBridge) -> None:
    for raw_line in sys.stdin:
        line = raw_line.strip()
        if not line:
            continue
        try:
            msg = json.loads(line)
        except json.JSONDecodeError as exc:
            resp = {
                "jsonrpc": "2.0",
                "id": None,
                "error": {"code": -32700, "message": f"Parse error: {exc}"},
            }
            sys.stdout.write(json.dumps(resp) + "\n")
            sys.stdout.flush()
            continue

        resp = bridge.handle_jsonrpc(msg)
        if resp is not None:
            sys.stdout.write(json.dumps(resp) + "\n")
            sys.stdout.flush()


def run_http(bridge: Topo2MCPBridge, listen: str) -> None:
    host, port_s = listen.rsplit(":", 1)
    port = int(port_s)

    class _MCPHTTPHandler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            sys.stderr.write(f"[mcp-http] {format % args}\n")

        def do_GET(self) -> None:  # noqa: N802
            if self.path in ("/healthz", "/readyz"):
                body = json.dumps(
                    {
                        "ok": True,
                        "service": SERVER_INFO["name"],
                        "session_id": bridge.session_id,
                        "actor_id": bridge.actor_id,
                        "target": bridge.direct_xplane_url or bridge.tool_gateway_url,
                    }
                ).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return
            self.send_response(404)
            self.end_headers()

        def do_POST(self) -> None:  # noqa: N802
            if self.path not in ("/mcp", "/"):
                self.send_response(404)
                self.end_headers()
                return
            length = int(self.headers.get("Content-Length") or "0")
            raw = self.rfile.read(min(length, 4 * 1024 * 1024))
            try:
                msg = json.loads(raw.decode("utf-8"))
            except Exception as exc:
                err = json.dumps(
                    {
                        "jsonrpc": "2.0",
                        "id": None,
                        "error": {"code": -32700, "message": f"Parse error: {exc}"},
                    }
                ).encode("utf-8")
                self.send_response(400)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(err)))
                self.end_headers()
                self.wfile.write(err)
                return

            resp = bridge.handle_jsonrpc(msg)
            if resp is None:
                self.send_response(202)
                self.end_headers()
                return
            encoded = json.dumps(resp).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(encoded)))
            self.end_headers()
            self.wfile.write(encoded)

    srv = ThreadingHTTPServer((host, port), _MCPHTTPHandler)
    sys.stderr.write(
        f"xplane-topo2 MCP HTTP bridge listening on http://{host}:{port}/mcp "
        f"(session={bridge.session_id}, actor={bridge.actor_id})\n"
    )
    srv.serve_forever()


def main() -> None:
    parser = argparse.ArgumentParser(
        description="Local MCP bridge forwarding tools to live xplane Topology 2 on GKE."
    )
    parser.add_argument(
        "--tool-gateway-url",
        default=os.environ.get("TOPO2_TOOL_GATEWAY_URL", "http://127.0.0.1:18081"),
        help="Sync tool bridge URL (kubectl port-forward to topo2-chat-gateway:8080 -> xplane:8080/v1/tools/execute).",
    )
    parser.add_argument(
        "--direct-xplane-url",
        default=os.environ.get("TOPO2_DIRECT_XPLANE_URL", ""),
        help="Optional direct xplane URL (for in-cluster/VPC mode where xplane can dial --callback-base-url).",
    )
    parser.add_argument(
        "--callback-base-url",
        default=os.environ.get("TOPO2_CALLBACK_BASE_URL", ""),
        help="Cluster-reachable callback base URL for --direct-xplane-url mode.",
    )
    parser.add_argument(
        "--callback-bind",
        default=os.environ.get("TOPO2_CALLBACK_BIND", "0.0.0.0:18099"),
        help="Local bind host:port for direct callback listener.",
    )
    parser.add_argument(
        "--session-id",
        default=os.environ.get("TOPO2_SESSION_ID", "local-dev-session-01"),
        help="X-Agent-Session-Id shared with xplane inference calls.",
    )
    parser.add_argument(
        "--atespace",
        default=os.environ.get("TOPO2_ATESPACE", "xplane-topo2"),
        help="Agent Substrate atespace name.",
    )
    parser.add_argument(
        "--actor-id",
        default=os.environ.get("TOPO2_ACTOR_ID", ""),
        help="Optional explicit Ate-Target-Actor (<atespace>/<actor>); derived from session-id if empty.",
    )
    parser.add_argument(
        "--timeout-s",
        type=float,
        default=float(os.environ.get("TOPO2_TIMEOUT_S", "120")),
        help="Per-tool execution timeout in seconds.",
    )
    parser.add_argument(
        "--canonical-names",
        action="store_true",
        default=os.environ.get("TOPO2_CANONICAL_NAMES", "").lower() in ("1", "true", "yes"),
        help="Advertise tools as Bash/Read/WebSearch for xplane O2 Frame-1 stateful classification.",
    )
    parser.add_argument(
        "--http",
        default="",
        help="Serve MCP over HTTP on host:port (e.g. 127.0.0.1:18090) instead of stdio.",
    )
    args = parser.parse_args()

    bridge = Topo2MCPBridge(
        tool_gateway_url=args.tool_gateway_url,
        session_id=args.session_id,
        actor_id=args.actor_id,
        atespace=args.atespace,
        timeout_s=args.timeout_s,
        canonical_names=args.canonical_names,
        direct_xplane_url=args.direct_xplane_url,
        callback_base_url=args.callback_base_url,
        callback_bind=args.callback_bind,
    )
    if args.http:
        run_http(bridge, args.http)
    else:
        run_stdio(bridge)


if __name__ == "__main__":
    main()
