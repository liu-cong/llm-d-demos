# SPDX-License-Identifier: Apache-2.0
"""Topology 2 ADK Agent wired to llm-d and tool-executor async gVisor tools."""

from __future__ import annotations

import asyncio
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import logging
import os
import subprocess
import threading
from typing import Any
from urllib.parse import parse_qs, urlparse
import uuid

from google.adk.agents import LlmAgent
from google.adk.models.lite_llm import LiteLlm
from google.adk.tools import ToolContext
import httpx

LOGGER = logging.getLogger("topo2_agent")

TOOL_EXECUTOR_URL = os.environ.get(
    "TOOL_EXECUTOR_URL",
    "http://tool-executor.topo2-agent.svc.cluster.local:8080",
).rstrip("/")
LLM_API_BASE = os.environ.get(
    "LLM_API_BASE", "http://agent-substrate-epp.llm-d-agent-substrate.svc:80/v1"
).rstrip("/")
LLM_MODEL = os.environ.get("LLM_MODEL", "openai/Qwen/Qwen3-32B")
LLM_API_KEY = os.environ.get("LLM_API_KEY", "dummy")

ATESPACE = os.environ.get("ATESPACE", "topo2-agent")
ACTOR_TEMPLATE = os.environ.get("ACTOR_TEMPLATE", "topo2-exec-actor")
ATE_API_ENDPOINT = os.environ.get("ATE_API_ENDPOINT", "api.ate-system.svc:443")
ATE_TOKEN_FILE = os.environ.get("ATE_TOKEN_FILE", "/var/run/ate/token")
KUBECTL_ATE_BIN = os.environ.get("KUBECTL_ATE_BIN", "/usr/local/bin/kubectl-ate")

CALLBACK_PORT = int(os.environ.get("ADK_CALLBACK_PORT", "18080"))
CALLBACK_BASE_URL = os.environ.get(
    "ADK_CALLBACK_BASE_URL",
    f"http://topo2-adk-web.topo2-agent.svc.cluster.local:{CALLBACK_PORT}",
).rstrip("/")
TOOL_TIMEOUT_S = float(os.environ.get("TOOL_TIMEOUT_S", "120"))


class _CallbackHub:
    """In-process HTTP server receiving async /callbacks/tool deliveries."""

    def __init__(self, port: int) -> None:
        self._port = port
        self._lock = threading.Lock()
        self._waiters: dict[str, tuple[asyncio.AbstractEventLoop, asyncio.Future[dict[str, Any]]]] = {}
        self._started = False
        self._server: ThreadingHTTPServer | None = None

    def ensure_started(self) -> None:
        with self._lock:
            if self._started:
                return
            hub = self

            class _Handler(BaseHTTPRequestHandler):
                def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                    LOGGER.debug("callback-http: " + format, *args)

                def do_GET(self) -> None:  # noqa: N802
                    if self.path.startswith("/healthz") or self.path.startswith("/readyz"):
                        body = json.dumps({"ok": True, "service": "topo2-adk-callback"}).encode()
                        self.send_response(200)
                        self.send_header("Content-Type", "application/json")
                        self.send_header("Content-Length", str(len(body)))
                        self.end_headers()
                        self.wfile.write(body)
                        return
                    self.send_response(404)
                    self.end_headers()

                def do_POST(self) -> None:  # noqa: N802
                    parsed = urlparse(self.path)
                    if parsed.path != "/callbacks/tool":
                        self.send_response(404)
                        self.end_headers()
                        return
                    length = int(self.headers.get("Content-Length") or "0")
                    raw = self.rfile.read(min(length, 4 * 1024 * 1024))
                    try:
                        payload = json.loads(raw.decode("utf-8"))
                    except Exception as exc:
                        err_body = json.dumps({"error": f"invalid json: {exc}"}).encode()
                        self.send_response(400)
                        self.send_header("Content-Type", "application/json")
                        self.send_header("Content-Length", str(len(err_body)))
                        self.end_headers()
                        self.wfile.write(err_body)
                        return

                    qs = parse_qs(parsed.query)
                    req_id = (qs.get("req_id") or [""])[0].strip() or str(payload.get("request_id") or "")
                    hub.deliver(req_id, payload)

                    ok_body = b'{"ok":true}'
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(ok_body)))
                    self.end_headers()
                    self.wfile.write(ok_body)

            server = ThreadingHTTPServer(("0.0.0.0", self._port), _Handler)
            server.daemon_threads = True
            t = threading.Thread(target=server.serve_forever, name="topo2-adk-callbacks", daemon=True)
            t.start()
            self._server = server
            self._started = True
            LOGGER.info("Started topo2 ADK callback server on 0.0.0.0:%d", self._port)

    def register(self, req_id: str) -> asyncio.Future[dict[str, Any]]:
        self.ensure_started()
        loop = asyncio.get_running_loop()
        fut: asyncio.Future[dict[str, Any]] = loop.create_future()
        with self._lock:
            self._waiters[req_id] = (loop, fut)
        return fut

    def cleanup(self, req_id: str) -> None:
        with self._lock:
            self._waiters.pop(req_id, None)

    def deliver(self, req_id: str, payload: dict[str, Any]) -> None:
        with self._lock:
            entry = self._waiters.pop(req_id, None)
        if entry is None:
            return
        loop, fut = entry

        def _resolve() -> None:
            if not fut.done():
                fut.set_result(payload)

        loop.call_soon_threadsafe(_resolve)


_CALLBACK_HUB = _CallbackHub(CALLBACK_PORT)
_ACTOR_LOCK = threading.Lock()
_KNOWN_ACTORS: set[str] = set()
_TURN_COUNTER = 0


def _derive_session_and_actor(tool_context: ToolContext | None) -> tuple[str, str, str]:
    session_id = ""
    if tool_context is not None:
        session = getattr(tool_context, "session", None)
        if session is not None and getattr(session, "id", None):
            session_id = str(session.id).strip()
        elif getattr(tool_context, "invocation_id", None):
            session_id = str(tool_context.invocation_id).strip()
    if not session_id:
        session_id = "adk-session-default"
    digest = hashlib.sha256(session_id.encode("utf-8")).hexdigest()[:8]
    actor_name = f"agent-{digest}"
    return session_id, actor_name, f"{ATESPACE}/{actor_name}"


def _ensure_actor_sync(actor_name: str) -> None:
    with _ACTOR_LOCK:
        if actor_name in _KNOWN_ACTORS:
            return
    cmd = [KUBECTL_ATE_BIN]
    if ATE_API_ENDPOINT:
        cmd.extend(["--endpoint", ATE_API_ENDPOINT])
    if ATE_TOKEN_FILE and os.path.isfile(ATE_TOKEN_FILE):
        cmd.extend(["--token-file", ATE_TOKEN_FILE])
    cmd.extend(["create", "actor", "-a", ATESPACE, "--template", ACTOR_TEMPLATE, actor_name])

    proc = subprocess.run(cmd, capture_output=True, text=True, timeout=30, check=False)
    combined = (proc.stderr or "") + "\n" + (proc.stdout or "")
    if proc.returncode != 0 and "already exists" not in combined.lower():
        raise RuntimeError(
            f"kubectl-ate create actor {ATESPACE}/{actor_name} failed (rc={proc.returncode}): {combined.strip()}"
        )
    with _ACTOR_LOCK:
        _KNOWN_ACTORS.add(actor_name)


async def _dispatch_tool_executor(
    tool_name: str,
    args: dict[str, Any],
    *,
    stateful: bool,
    tool_context: ToolContext | None,
) -> dict[str, Any]:
    global _TURN_COUNTER
    session_id, actor_name, actor_ref = _derive_session_and_actor(tool_context)

    if stateful:
        await asyncio.to_thread(_ensure_actor_sync, actor_name)

    req_id = f"adk-{tool_name.lower()}-{uuid.uuid4().hex[:10]}"
    _TURN_COUNTER += 1
    turn_idx = _TURN_COUNTER
    fut = _CALLBACK_HUB.register(req_id)

    payload = {
        "request_id": req_id,
        "session_id": session_id,
        "actor_id": actor_ref,
        "actor_role": "tool-executor",
        "turn_index": turn_idx,
        "tool_name": tool_name,
        "args_json": json.dumps(args),
        "callback_url": f"{CALLBACK_BASE_URL}/callbacks/tool?req_id={req_id}",
    }
    headers = {
        "Content-Type": "application/json",
        "X-Agent-Session-Id": session_id,
        "Ate-Target-Actor": actor_ref,
        "X-Actor-Role": "tool-executor",
    }

    try:
        async with httpx.AsyncClient(timeout=30.0) as client:
            resp = await client.post(
                f"{TOOL_EXECUTOR_URL}/v1/tools/execute",
                json=payload,
                headers=headers,
            )
        if resp.status_code != 202:
            _CALLBACK_HUB.cleanup(req_id)
            raise RuntimeError(
                f"tool-executor /v1/tools/execute returned HTTP {resp.status_code}: {resp.text[:400]}"
            )

        ack_headers = {
            "x_tool_route_target": resp.headers.get("X-Tool-Route-Target", ""),
            "x_tool_stateful": resp.headers.get("X-Tool-Stateful", ""),
            "x_tool_wait_estimate_ms": resp.headers.get("X-Tool-Wait-Estimate-Ms", ""),
        }
        result = await asyncio.wait_for(fut, timeout=TOOL_TIMEOUT_S)
    except Exception:
        _CALLBACK_HUB.cleanup(req_id)
        raise

    err_msg = str(result.get("error_message") or "")
    return {
        "status": "error" if err_msg else "ok",
        "tool_name": result.get("tool_name") or tool_name,
        "route_target": result.get("route_target") or ack_headers["x_tool_route_target"],
        "stateful": bool(result.get("stateful", stateful)),
        "actor_id": result.get("actor_id") or actor_ref,
        "exec_duration_ms": result.get("exec_duration_ms", 0.0),
        "wake_wait_ms": result.get("wake_wait_ms", 0.0),
        "was_prewarmed": bool(result.get("was_prewarmed", False)),
        "stdout": str(result.get("output") or ""),
        "error": err_msg,
    }


async def run_sandbox_shell(command: str, tool_context: ToolContext) -> dict[str, Any]:
    """Execute a shell command inside the isolated gVisor sandbox actor via tool-executor.

    Args:
        command: Shell command to run in /workspace inside the gVisor actor.
    """
    return await _dispatch_tool_executor(
        "Bash",
        {"command": command},
        stateful=True,
        tool_context=tool_context,
    )


async def read_sandbox_file(path: str, tool_context: ToolContext) -> dict[str, Any]:
    """Read a file inside the gVisor sandbox /workspace via tool-executor.

    Args:
        path: File path inside /workspace to read.
    """
    return await _dispatch_tool_executor(
        "Read",
        {"path": path},
        stateful=True,
        tool_context=tool_context,
    )


async def web_search_stateless(query: str, tool_context: ToolContext) -> dict[str, Any]:
    """Run a documentation search via tool-executor.

    Args:
        query: Search query string.
    """
    return await _dispatch_tool_executor(
        "WebSearch",
        {"query": query},
        stateful=True,
        tool_context=tool_context,
    )


# Start callback server eagerly when ADK loads the agent module.
_CALLBACK_HUB.ensure_started()

root_agent = LlmAgent(
    name="topo2_coding_agent",
    model=LiteLlm(
        model=LLM_MODEL,
        api_base=LLM_API_BASE,
        api_key=LLM_API_KEY,
        extra_body={"chat_template_kwargs": {"enable_thinking": False}},
    ),
    description=(
        "Topology 2 Split-Plane Coding Agent backed by llm-d inference "
        "and Agent Substrate gVisor sandbox execution via tool-executor."
    ),
    instruction=(
        "You are a Topology 2 Autonomous Coding Agent running on GKE with "
        "split-plane tool execution via tool-executor. Use `run_sandbox_shell` for "
        "shell commands in the gVisor sandbox, `read_sandbox_file` to read files in "
        "/workspace, and `web_search_stateless` for documentation searches. "
        "Always report the exact command output and route_target clearly."
    ),
    tools=[run_sandbox_shell, read_sandbox_file, web_search_stateless],
)
