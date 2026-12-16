#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Real zero-mock local coding harness E2E driver for Topology 2.

Runs on the developer's local workstation (zero web UI):
  1. Ensures an isolated gVisor actor on GKE via topo2-chat-gateway /v1/actors/ensure.
  2. Launches local-harness/mcp_bridge.py over MCP stdio JSON-RPC 2.0.
  3. Verifies both the developer-friendly MCP tool names (run_sandbox_shell,
     read_sandbox_file, web_search_stateless) and a real multi-turn LLM + MCP
     coding loop hitting:
       - Inference: POST infer-gateway:8080/v1/chat/completions -> llm-d router
       - Tools: MCP stdio -> mcp_bridge.py -> topo2-chat-gateway ->
         tool-executor:8080/v1/tools/execute -> live gVisor topo2-exec-actor
         over SPIFFE mTLS
  4. Captures exact before/after infer-gateway and tool-executor metrics deltas
     and verifies zero upstream errors.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import subprocess
import sys
import time
from typing import Any
from urllib import error as urllib_error
from urllib import request as urllib_request

THINK_RE = re.compile(r"<think>.*?</think>\s*", re.DOTALL)


def http_json(
    method: str,
    url: str,
    payload: dict[str, Any] | None = None,
    headers: dict[str, str] | None = None,
    timeout_s: float = 180.0,
) -> tuple[int, dict[str, str], dict[str, Any]]:
    body = json.dumps(payload).encode("utf-8") if payload is not None else None
    req_headers = dict(headers or {})
    if body is not None:
        req_headers.setdefault("Content-Type", "application/json")
    req = urllib_request.Request(url, data=body, headers=req_headers, method=method)
    try:
        with urllib_request.urlopen(req, timeout=timeout_s) as resp:
            raw = resp.read().decode("utf-8")
            resp_headers = {k.lower(): v for k, v in resp.headers.items()}
            return resp.status, resp_headers, json.loads(raw) if raw.strip() else {}
    except urllib_error.HTTPError as exc:
        err_raw = exc.read().decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"{method} {url} HTTP {exc.code}: {err_raw[:500]}") from exc
    except urllib_error.URLError as exc:
        raise RuntimeError(f"{method} {url} failed: {exc.reason}") from exc


class MCPStdioClient:
    """Minimal zero-dependency MCP JSON-RPC 2.0 stdio client."""

    def __init__(self, cmd: list[str]) -> None:
        self._proc = subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=sys.stderr,
            text=True,
            bufsize=1,
        )
        self._next_id = 0

    def _call(self, method: str, params: dict[str, Any] | None = None) -> dict[str, Any]:
        assert self._proc.stdin is not None and self._proc.stdout is not None
        self._next_id += 1
        req_id = self._next_id
        msg: dict[str, Any] = {"jsonrpc": "2.0", "id": req_id, "method": method}
        if params is not None:
            msg["params"] = params
        self._proc.stdin.write(json.dumps(msg) + "\n")
        self._proc.stdin.flush()
        line = self._proc.stdout.readline()
        if not line:
            raise RuntimeError(f"MCP server closed stdout while waiting for {method}")
        resp = json.loads(line)
        if "error" in resp:
            raise RuntimeError(f"MCP {method} error: {resp['error']}")
        return resp["result"]

    def _notify(self, method: str, params: dict[str, Any] | None = None) -> None:
        assert self._proc.stdin is not None
        msg: dict[str, Any] = {"jsonrpc": "2.0", "method": method}
        if params is not None:
            msg["params"] = params
        self._proc.stdin.write(json.dumps(msg) + "\n")
        self._proc.stdin.flush()

    def initialize(self) -> dict[str, Any]:
        res = self._call(
            "initialize",
            {
                "protocolVersion": "2024-11-05",
                "capabilities": {},
                "clientInfo": {"name": "topo2-local-agent-cli", "version": "1.0.0"},
            },
        )
        self._notify("notifications/initialized")
        return res

    def list_tools(self) -> list[dict[str, Any]]:
        return list(self._call("tools/list").get("tools") or [])

    def call_tool(self, name: str, arguments: dict[str, Any]) -> dict[str, Any]:
        res = self._call("tools/call", {"name": name, "arguments": arguments})
        if res.get("isError"):
            text = (res.get("content") or [{}])[0].get("text", "unknown MCP tool error")
            raise RuntimeError(f"MCP tool {name} returned error: {text}")
        structured = res.get("structuredContent")
        if isinstance(structured, dict):
            return structured
        text = (res.get("content") or [{}])[0].get("text", "{}")
        return json.loads(text)

    def close(self) -> None:
        if self._proc.stdin:
            self._proc.stdin.close()
        try:
            self._proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            self._proc.kill()
            self._proc.wait(timeout=5)


def mcp_tools_to_openai(tools: list[dict[str, Any]]) -> list[dict[str, Any]]:
    out = []
    for t in tools:
        out.append(
            {
                "type": "function",
                "function": {
                    "name": t["name"],
                    "description": t.get("description", ""),
                    "parameters": t.get("inputSchema", {"type": "object", "properties": {}}),
                },
            }
        )
    return out


def clean_assistant_text(raw: Any) -> str:
    if not isinstance(raw, str):
        return str(raw or "")
    return THINK_RE.sub("", raw).strip()


def run_e2e(args: argparse.Namespace) -> None:
    session_id = args.session_id
    digest = hashlib.sha256(session_id.encode("utf-8")).hexdigest()[:8]
    actor_id = args.actor_id or f"{args.atespace}/agent-{digest}"
    bridge_script = os.path.join(os.path.dirname(os.path.abspath(__file__)), "mcp_bridge.py")

    print("=" * 78)
    print("Topology 2 Stage 1: Local Native CLI -> Remote GKE Cloud Sandbox [LIVE-GKE]")
    print("=" * 78)
    print(f"Timestamp (UTC)   : {time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())}")
    print(f"Session ID        : {session_id}")
    print(f"Target Actor      : {actor_id}")
    print(f"Infer Gateway URL : {args.infer_url} (port-forwarded to infer-gateway:8080)")
    print(f"Tool Gateway URL  : {args.tool_gateway_url} (port-forwarded to topo2-chat-gateway:8080)")
    print(f"Tool Executor URL : {args.tool_executor_url or 'n/a'} (port-forwarded to tool-executor:8080)")
    print(f"Upstream Model    : {args.model}")
    print()

    # 1. Verify infer-gateway / tool-executor config & capture baseline metrics.
    _, _, infer_cfg = http_json("GET", f"{args.infer_url}/v1alpha/config")
    _, _, infer_before = http_json("GET", f"{args.infer_url}/v1/metrics")
    _, _, gw_before = http_json("GET", f"{args.tool_gateway_url}/healthz")
    tool_before: dict[str, Any] = {}
    if args.tool_executor_url:
        _, _, tool_before = http_json("GET", f"{args.tool_executor_url}/v1/metrics")
    print("[1/5] Live Plane Config:")
    print(
        f"      infer-gateway: pubsub={infer_cfg.get('pubsub_enabled')} | "
        f"stream={infer_cfg.get('stream_enabled')} | "
        f"kv_offload={infer_cfg.get('kv_offload_enabled')}"
    )
    print()

    # 2. Provision real gVisor actor from golden snapshot via topo2-chat-gateway.
    t_ens = time.monotonic()
    _, _, ensure_res = http_json(
        "POST",
        f"{args.tool_gateway_url}/v1/actors/ensure",
        {"session_id": session_id, "actor_id": actor_id},
    )
    ens_ms = (time.monotonic() - t_ens) * 1000.0
    print(
        f"[2/5] Ensured live gVisor actor: {ensure_res['actor_id']} "
        f"(template={ensure_res['template']}, {ens_ms:.1f} ms)"
    )
    print()

    # 3. Verify developer-friendly MCP tool names directly via stdio JSON-RPC.
    print("[3/5] Verifying local MCP stdio bridge (run_sandbox_shell, read_sandbox_file, web_search_stateless):")
    mcp_friendly = MCPStdioClient(
        [
            sys.executable,
            bridge_script,
            "--tool-gateway-url",
            args.tool_gateway_url,
            "--session-id",
            session_id,
            "--actor-id",
            actor_id,
        ]
    )
    try:
        init_info = mcp_friendly.initialize()
        listed = [t["name"] for t in mcp_friendly.list_tools()]
        print(
            f"      MCP server={init_info['serverInfo']['name']} v{init_info['serverInfo']['version']} "
            f"| tools/list={listed}"
        )
        probe = mcp_friendly.call_tool(
            "run_sandbox_shell",
            {"command": "echo 'mcp-bridge-live-ok' > /workspace/mcp_probe.txt && cat /workspace/mcp_probe.txt"},
        )
        print(
            f"      tools/call run_sandbox_shell -> route={probe.get('route_target')} "
            f"actor={probe.get('actor_id')} exec={probe.get('exec_duration_ms')}ms "
            f"wake={probe.get('wake_wait_ms')}ms output={probe.get('output', '').strip()!r}"
        )
    finally:
        mcp_friendly.close()
    print()

    # 4. Run full multi-turn local harness loop:
    #    Local CLI -> infer-gateway:8080/v1/chat/completions (Qwen/Qwen3-32B)
    #    Local CLI -> MCP stdio -> topo2-chat-gateway -> tool-executor:8080/v1/tools/execute
    print("[4/5] Running Live Multi-Turn Local Harness Session (infer-gateway + MCP stdio -> tool-executor):")
    mcp = MCPStdioClient(
        [
            sys.executable,
            bridge_script,
            "--canonical-names",
            "--tool-gateway-url",
            args.tool_gateway_url,
            "--session-id",
            session_id,
            "--atespace",
            args.atespace,
            "--actor-id",
            actor_id,
        ]
    )
    total_prompt_tokens = 0
    total_completion_tokens = 0
    turn_summaries: list[dict[str, Any]] = []

    try:
        mcp.initialize()
        mcp_tools = mcp.list_tools()
        openai_tools = mcp_tools_to_openai(mcp_tools)
        print(f"      Registered MCP tools: {[t['name'] for t in mcp_tools]}")
        print()

        messages: list[dict[str, Any]] = [
            {
                "role": "system",
                "content": (
                    "You are a local developer's coding agent connected to a remote GKE "
                    "gVisor sandbox via MCP tools (`Bash`, `Read`, `WebSearch`). "
                    "Follow the user's instructions strictly one tool call at a time and "
                    "report exact observed outputs concisely."
                ),
            }
        ]

        user_prompts = [
            (
                "Step 1: Call `Bash` to run `uname -a && hostname && "
                "echo 'topo2-v1-state-persisted' > /workspace/v1_proof.txt` "
                "in the remote gVisor sandbox. Wait for the result before summarizing."
            ),
            (
                "Step 2: Now call `WebSearch` with query `'llm-d disaggregated coding agent'` "
                "to test tool routing through tool-executor."
            ),
            (
                "Step 3: Now call `Read` on `/workspace/v1_proof.txt` to verify that our "
                "gVisor sandbox filesystem persisted cleanly across turns, then give a concise final summary."
            ),
        ]

        infer_headers = {
            "X-Agent-Session-Id": session_id,
            "Ate-Target-Actor": actor_id,
            "X-Actor-Role": "tool-executor",
        }

        llm_call_idx = 0
        for step_idx, prompt in enumerate(user_prompts, start=1):
            print(f"--- User Turn {step_idx} ---")
            print(f"User> {prompt}")
            messages.append({"role": "user", "content": prompt})

            for inner in range(4):
                llm_call_idx += 1
                infer_body: dict[str, Any] = {
                    "model": args.model,
                    "messages": messages,
                    "tools": openai_tools,
                    "tool_choice": "auto",
                    "temperature": 0.0,
                    "max_tokens": 640,
                }
                t_llm = time.monotonic()
                status, resp_hdrs, comp = http_json(
                    "POST",
                    f"{args.infer_url}/v1/chat/completions",
                    infer_body,
                    headers=infer_headers,
                    timeout_s=180.0,
                )
                llm_ms = (time.monotonic() - t_llm) * 1000.0
                if status != 200:
                    raise RuntimeError(f"infer-gateway /v1/chat/completions HTTP {status}: {comp}")

                usage = comp.get("usage") or {}
                p_tok = int(usage.get("prompt_tokens") or 0)
                c_tok = int(usage.get("completion_tokens") or 0)
                total_prompt_tokens += p_tok
                total_completion_tokens += c_tok

                choice = (comp.get("choices") or [{}])[0]
                assistant_msg = choice.get("message") or {}
                tool_calls = assistant_msg.get("tool_calls") or []
                wait_est = resp_hdrs.get("x-llm-wait-estimate-ms", "n/a")

                print(
                    f"  [LLM #{llm_call_idx}] HTTP 200 ({llm_ms:.1f} ms | "
                    f"prompt={p_tok} tok, completion={c_tok} tok | "
                    f"X-LLM-Wait-Estimate-Ms={wait_est})"
                )

                messages.append(assistant_msg)

                if not tool_calls:
                    reply_text = clean_assistant_text(assistant_msg.get("content", ""))
                    print(f"Assistant> {reply_text}")
                    print()
                    break

                for tc in tool_calls:
                    fn = tc.get("function") or {}
                    fn_name = str(fn.get("name") or "")
                    fn_args_raw = str(fn.get("arguments") or "{}")
                    fn_args = json.loads(fn_args_raw) if fn_args_raw.strip() else {}
                    tc_id = str(tc.get("id") or f"call_{llm_call_idx}")

                    print(f"  [MCP tools/call] {fn_name}({json.dumps(fn_args)})")
                    tool_res = mcp.call_tool(fn_name, fn_args)
                    out_preview = str(tool_res.get("output") or "").strip().replace("\n", " | ")
                    print(
                        f"    -> route={tool_res.get('route_target')} | "
                        f"stateful={tool_res.get('stateful')} | "
                        f"actor={tool_res.get('actor_id')} | "
                        f"exec={tool_res.get('exec_duration_ms')}ms | "
                        f"wake={tool_res.get('wake_wait_ms')}ms | "
                        f"was_prewarmed={tool_res.get('was_prewarmed')} | "
                        f"bridge_wall={tool_res.get('bridge_wall_ms')}ms"
                    )
                    print(f"    -> stdout: {out_preview[:240]}")

                    turn_summaries.append(
                        {
                            "step": step_idx,
                            "tool": fn_name,
                            "route_target": tool_res.get("route_target"),
                            "stateful": tool_res.get("stateful"),
                            "exec_ms": tool_res.get("exec_duration_ms"),
                            "wake_ms": tool_res.get("wake_wait_ms"),
                            "was_prewarmed": tool_res.get("was_prewarmed"),
                            "output": str(tool_res.get("output") or "").strip(),
                        }
                    )

                    messages.append(
                        {
                            "role": "tool",
                            "tool_call_id": tc_id,
                            "name": fn_name,
                            "content": json.dumps(
                                {
                                    "route_target": tool_res.get("route_target"),
                                    "actor_id": tool_res.get("actor_id"),
                                    "exec_duration_ms": tool_res.get("exec_duration_ms"),
                                    "wake_wait_ms": tool_res.get("wake_wait_ms"),
                                    "was_prewarmed": tool_res.get("was_prewarmed"),
                                    "output": tool_res.get("output"),
                                }
                            ),
                        }
                    )
    finally:
        mcp.close()

    # Wait briefly for any trailing callbacks to settle in metrics.
    time.sleep(1.0)
    _, _, infer_after = http_json("GET", f"{args.infer_url}/v1/metrics")
    _, _, gw_after = http_json("GET", f"{args.tool_gateway_url}/healthz")
    tool_after: dict[str, Any] = {}
    if args.tool_executor_url:
        _, _, tool_after = http_json("GET", f"{args.tool_executor_url}/v1/metrics")

    infer_req_delta = (
        int(infer_after.get("stream_requests", 0))
        + int(infer_after.get("pubsub_published", 0))
        - int(infer_before.get("stream_requests", 0))
        - int(infer_before.get("pubsub_published", 0))
    )
    infer_err_delta = (
        int(infer_after.get("stream_errors", 0))
        + int(infer_after.get("pubsub_publish_errors", 0))
        - int(infer_before.get("stream_errors", 0))
        - int(infer_before.get("pubsub_publish_errors", 0))
    )
    gw_tool_delta = int(gw_after.get("tool_calls_total", 0)) - int(gw_before.get("tool_calls_total", 0))
    gw_err_delta = int(gw_after.get("errors_total", 0)) - int(gw_before.get("errors_total", 0))

    print("[5/5] Live Plane Metrics Delta (Before -> After):")
    print(f"      Total tokens: prompt={total_prompt_tokens}, completion={total_completion_tokens}")
    print(f"      infer-gateway requests delta : +{infer_req_delta} (errors=+{infer_err_delta})")
    print(f"      chat-gateway tools delta     : +{gw_tool_delta} (errors=+{gw_err_delta})")
    if tool_after:
        te_stateful_delta = int(tool_after.get("tools_stateful", 0)) - int(tool_before.get("tools_stateful", 0))
        te_cb_err_delta = int(tool_after.get("callback_errors", 0)) - int(tool_before.get("callback_errors", 0))
        print(f"      tool-executor stateful delta : +{te_stateful_delta} (callback_errors=+{te_cb_err_delta})")
    print()

    # Strict live verification assertions (fail hard if any plane was bypassed!).
    failures: list[str] = []
    if infer_req_delta < 3:
        failures.append(f"expected infer-gateway request delta >= 3, got {infer_req_delta}")
    if infer_err_delta != 0:
        failures.append(f"expected 0 infer-gateway errors, got {infer_err_delta}")
    if gw_tool_delta < 3:
        failures.append(f"expected chat-gateway tool_calls_total delta >= 3, got {gw_tool_delta}")
    if gw_err_delta != 0:
        failures.append(f"expected 0 chat-gateway errors, got {gw_err_delta}")
    if not any("4.19.0-gvisor" in str(t.get("output", "")) for t in turn_summaries):
        failures.append("missing live 4.19.0-gvisor kernel output from Bash tool call")
    if not any("topo2-v1-state-persisted" in str(t.get("output", "")) for t in turn_summaries):
        failures.append("missing persisted /workspace/v1_proof.txt content from Read tool call")

    if failures:
        print("VERIFICATION FAILED:")
        for f in failures:
            print(f"  - {f}")
        sys.exit(1)

    print("VERIFICATION PASSED: Live Stage 1 Local CLI -> Cloud Dual-Plane E2E Verified!")
    print("  - Real infer-gateway /v1/chat/completions -> llm-d Qwen/Qwen3-32B")
    print("  - Real MCP stdio bridge -> topo2-chat-gateway -> tool-executor -> gVisor actor")
    print("  - Persisted /workspace state verified with zero upstream errors")


def main() -> None:
    parser = argparse.ArgumentParser(description="Live Stage 1 local harness E2E runner.")
    parser.add_argument("--infer-url", default="http://127.0.0.1:18080")
    parser.add_argument("--tool-gateway-url", default="http://127.0.0.1:18081")
    parser.add_argument("--tool-executor-url", default="")
    parser.add_argument("--atespace", default="topo2-agent")
    parser.add_argument(
        "--session-id",
        default=f"local-cli-e2e-{time.strftime('%Y%m%d-%H%M%S', time.gmtime())}",
    )
    parser.add_argument("--actor-id", default="")
    parser.add_argument("--model", default="Qwen/Qwen3-32B")
    args = parser.parse_args()
    run_e2e(args)


if __name__ == "__main__":
    main()
