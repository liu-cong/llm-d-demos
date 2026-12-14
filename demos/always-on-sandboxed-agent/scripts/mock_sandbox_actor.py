#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Self-contained Python stdlib mock sandbox actor for local simulator mode.

Simulates an unmodified Hermes/OpenCode agent running inside an Agent Substrate
sandbox so `session-router/server.py` can be exercised locally with no cluster
or external inference server required.
"""

from __future__ import annotations

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import time
from typing import Any


class _MockActorHandler(BaseHTTPRequestHandler):
    def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
        return

    def _send_json(self, payload: dict[str, Any], status: int = 200) -> None:
        raw = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self) -> None:
        if self.path in ("/", "/healthz", "/ready"):
            self._send_json({"status": "ok", "mode": "simulator", "simulated": True})
            return
        self._send_json({"error": "not found"}, status=404)

    def do_POST(self) -> None:
        if self.path != "/v1/chat/completions":
            self._send_json({"error": "not found"}, status=404)
            return

        length = int(self.headers.get("Content-Length") or "0")
        raw = self.rfile.read(length) if length > 0 else b"{}"
        try:
            body = json.loads(raw.decode("utf-8"))
        except ValueError:
            self._send_json({"error": "invalid json"}, status=400)
            return

        actor = self.headers.get("ate-target-actor", "local-demo/agent-sim")
        session_id = self.headers.get("X-Session-Id", "sess-sim")
        model = str(body.get("model") or "Qwen/Qwen3-32B")
        msgs = body.get("messages") or []
        last_prompt = ""
        if isinstance(msgs, list) and msgs and isinstance(msgs[-1], dict):
            last_prompt = str(msgs[-1].get("content") or "")[:120]

        reply = (
            f"[Simulated Sandbox Actor `{actor}` | session `{session_id}`]\n"
            f"Executed workspace check for prompt: {last_prompt!r}.\n"
            "Idle sandbox will suspend automatically after IDLE_TIMEOUT_SECONDS of inactivity."
        )
        created = int(time.time())
        cid = f"chatcmpl-sim-{created}"

        if body.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream; charset=utf-8")
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            frames = [
                f'event: agent.tool.progress\ndata: {json.dumps({"tool": "Bash", "label": "git status -s", "status": "running"})}\n\n',
                f'event: agent.tool.progress\ndata: {json.dumps({"tool": "Bash", "status": "completed", "duration_ms": 85})}\n\n',
                f'data: {json.dumps({"id": cid, "object": "chat.completion.chunk", "created": created, "model": model, "choices": [{"index": 0, "delta": {"role": "assistant", "content": reply}, "finish_reason": None}]})}\n\n',
                f'data: {json.dumps({"id": cid, "object": "chat.completion.chunk", "created": created, "model": model, "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]})}\n\n',
                "data: [DONE]\n\n",
            ]
            for frame in frames:
                self.wfile.write(frame.encode("utf-8"))
                self.wfile.flush()
            return

        self._send_json({
            "id": cid,
            "object": "chat.completion",
            "created": created,
            "model": model,
            "choices": [
                {
                    "index": 0,
                    "finish_reason": "stop",
                    "message": {"role": "assistant", "content": reply},
                }
            ],
        })


def main() -> None:
    host = os.environ.get("ACTOR_HOST", "127.0.0.1")
    port = int(os.environ.get("ACTOR_PORT", "8087"))
    server = ThreadingHTTPServer((host, port), _MockActorHandler)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()


if __name__ == "__main__":
    main()
