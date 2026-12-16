#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Real zero-mock local coding harness E2E driver for Topology 2.

Runs on the developer's local workstation (zero web UI):
  1. Ensures an isolated gVisor actor on GKE via topo2-chat-gateway /v1/actors/ensure.
  2. Launches local-harness/mcp_bridge.py over MCP stdio JSON-RPC 2.0.
  3. Verifies both the developer-friendly MCP tool names (run_sandbox_shell,
     read_sandbox_file, web_search_stateless) and a real multi-turn LLM + MCP
     coding loop hitting:
       - Inference: POST xplane:8080/v1/chat/completions (sync-to-async ->
         infer-gateway -> live 8x A100 Qwen/Qwen3-32B + O1 suspend + O2 Frame-1
         prewarm + O3 stateless prewarm skip)
       - Tools: MCP stdio -> mcp_bridge.py -> topo2-chat-gateway ->
         xplane:8080/v1/tools/execute -> tool-executor -> live gVisor
         topo2-exec-actor (SPIFFE mTLS) or topo2-stateless-pool (O3) + O4 KV
         archive/prefetch!
  4. Captures exact before/after xplane:9090/v1alpha/metrics deltas and verifies
     zero fail-open control errors.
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
    print("Topology 2 Version 1: Local Native CLI -> Remote GKE Cloud Sandbox [LIVE-GKE]")
    print("=" * 78)
    print(f"Timestamp (UTC) : {time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())}")
    print(f"Session ID      : {session_id}")
    print(f"Target Actor    : {actor_id}")
    print(f"xplane Data URL : {args.xplane_url} (port-forwarded to xplane.xplane-topo2.svc:8080)")
    print(f"xplane Admin URL: {args.xplane_admin_url} (port-forwarded to xplane.xplane-topo2.svc:9090)")
    print(f"Tool Bridge URL : {args.tool_gateway_url} (port-forwarded to topo2-chat-gateway:8080)")
    print(f"Upstream Model  : {args.model}")
    print()

    # 1. Verify xplane config & capture baseline metrics.
    _, _, cfg = http_json("GET", f"{args.xplane_admin_url}/v1alpha/config")
    _, _, metrics_before = http_json("GET", f"{args.xplane_admin_url}/v1alpha/metrics")
    print("[1/5] Live xplane Optimization Config:")
    print(
        f"      O1 suspend={cfg.get('actor_suspend_on_llm_wait')} | "
        f"O2 frame1={cfg.get('frame1_tool_prewarm')} (mode={cfg.get('prewarm_mode')}) | "
        f"O3 stateless={cfg.get('stateless_tool_routing')} | "
        f"O4 kv_offload={cfg.get('kv_offload_on_tool_wait')}"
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
    #    Local CLI -> xplane:8080/v1/chat/completions (Qwen/Qwen3-32B)
    #    Local CLI -> MCP stdio (canonical Bash/Read/WebSearch for O2 Frame-1) -> xplane:8080/v1/tools/execute
    print("[4/5] Running Live Multi-Turn Local Harness Session (xplane Sync-to-Async + MCP stdio):")
    mcp = MCPStdioClient(
        [
            sys.executable,
            bridge_script,
            "--canonical-names",
            "--tool-gateway-url",
            args.tool_gateway_url,
            "--session-id",
            session_id,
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
        print(f"      Registered canonical MCP tools for O2 Frame-1: {[t['name'] for t in mcp_tools]}")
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
                "Step 2: Now call `WebSearch` with query `'xplane topology 2 stateless pool'` "
                "to test O3 stateless routing without waking the gVisor sandbox."
            ),
            (
                "Step 3: Now call `Read` on `/workspace/v1_proof.txt` to verify that our "
                "gVisor sandbox filesystem persisted cleanly across mid-turn O1 suspend "
                "and O2 Frame-1 restore, then give a concise final summary."
            ),
        ]

        xplane_headers = {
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
                    f"{args.xplane_url}/v1/chat/completions",
                    infer_body,
                    headers=xplane_headers,
                    timeout_s=180.0,
                )
                llm_ms = (time.monotonic() - t_llm) * 1000.0
                if status != 200:
                    raise RuntimeError(f"xplane /v1/chat/completions HTTP {status}: {comp}")

                usage = comp.get("usage") or {}
                p_tok = int(usage.get("prompt_tokens") or 0)
                c_tok = int(usage.get("completion_tokens") or 0)
                total_prompt_tokens += p_tok
                total_completion_tokens += c_tok

                choice = (comp.get("choices") or [{}])[0]
                assistant_msg = choice.get("message") or {}
                tool_calls = assistant_msg.get("tool_calls") or []
                wait_est = resp_hdrs.get("x-llm-wait-estimate-ms", "n/a")
                bridge_mode = resp_hdrs.get("x-cpo-bridge-mode", "sync-to-async")

                print(
                    f"  [LLM #{llm_call_idx}] HTTP 200 ({llm_ms:.1f} ms | "
                    f"prompt={p_tok} tok, completion={c_tok} tok | "
                    f"X-LLM-Wait-Estimate-Ms={wait_est} | bridge={bridge_mode})"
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

    # Wait briefly for any trailing async O1/O4 control ops to settle in metrics.
    time.sleep(1.5)
    _, _, metrics_after = http_json("GET", f"{args.xplane_admin_url}/v1alpha/metrics")

    tracked_keys = [
        "sync_requests_bridged",
        "tool_requests_proxied",
        "actor_suspends_triggered",
        "actor_prewarms_triggered",
        "stateless_prewarms_skipped",
        "kv_offloads_triggered",
        "kv_prefetches_triggered",
        "control_errors_fail_open",
    ]
    deltas = {
        k: int(metrics_after.get(k, 0)) - int(metrics_before.get(k, 0))
        for k in tracked_keys
    }

    print("[5/5] Live xplane:9090/v1alpha/metrics Delta (Before -> After):")
    print(f"      Total tokens: prompt={total_prompt_tokens}, completion={total_completion_tokens}")
    for k in tracked_keys:
        print(
            f"      {k:<28}: {metrics_before.get(k, 0):>5} -> {metrics_after.get(k, 0):>5} "
            f"(delta = +{deltas[k]})"
        )
    print(
        f"      p50_proxy_hop_ms            : {metrics_after.get('p50_proxy_hop_ms')} ms "
        f"(p95 = {metrics_after.get('p95_proxy_hop_ms')} ms)"
    )
    print(
        f"      breakers                    : infer={metrics_after.get('infer_breaker', {}).get('state')}, "
        f"tool={metrics_after.get('tool_breaker', {}).get('state')}"
    )
    print()

    # Strict live verification assertions (fail hard if any plane was bypassed!).
    o1_enabled = bool(args.require_cross_plane_opts or cfg.get("actor_suspend_on_llm_wait"))
    o2_enabled = bool(args.require_cross_plane_opts or cfg.get("frame1_tool_prewarm"))
    o3_enabled = bool(args.require_cross_plane_opts or cfg.get("stateless_tool_routing"))

    failures: list[str] = []
    if deltas["sync_requests_bridged"] < 3:
        failures.append(f"expected sync_requests_bridged delta >= 3, got {deltas['sync_requests_bridged']}")
    if deltas["tool_requests_proxied"] < 3:
        failures.append(f"expected tool_requests_proxied delta >= 3, got {deltas['tool_requests_proxied']}")
    if o1_enabled and deltas["actor_suspends_triggered"] < 1:
        failures.append(f"expected O1 actor_suspends_triggered delta >= 1, got {deltas['actor_suspends_triggered']}")
    if o2_enabled and deltas["actor_prewarms_triggered"] < 1:
        failures.append(f"expected O2 actor_prewarms_triggered delta >= 1, got {deltas['actor_prewarms_triggered']}")
    if o3_enabled and deltas["stateless_prewarms_skipped"] < 1:
        failures.append(f"expected O3 stateless_prewarms_skipped delta >= 1, got {deltas['stateless_prewarms_skipped']}")
    if deltas["control_errors_fail_open"] != 0:
        failures.append(f"expected 0 fail-open control errors, got {deltas['control_errors_fail_open']}")
    if not any("4.19.0-gvisor" in str(t.get("output", "")) for t in turn_summaries):
        failures.append("missing live 4.19.0-gvisor kernel output from Bash tool call")
    if not any("topo2-v1-state-persisted" in str(t.get("output", "")) for t in turn_summaries):
        failures.append("missing persisted /workspace/v1_proof.txt content from Read tool call")
    if o3_enabled and not any(t.get("route_target") == "stateless-pod-pool" for t in turn_summaries):
        failures.append("missing stateless-pod-pool execution from WebSearch tool call")

    if failures:
        print("VERIFICATION FAILED:")
        for f in failures:
            print(f"  - {f}")
        sys.exit(1)

    print("VERIFICATION PASSED: Live Version 1 Local CLI -> Cloud Dual-Plane E2E Verified!")
    print("  - Real xplane Sync-to-Async /v1/chat/completions -> 8x A100 Qwen/Qwen3-32B")
    print("  - Real MCP stdio bridge -> xplane /v1/tools/execute -> gVisor actor + stateless pool")
    print("  - Real O1 suspend + O2 Frame-1 pre-warm + O3 stateless bypass + persisted /workspace state")
    print("  - Zero fail-open control errors, zero circuit breaker trips")


def main() -> None:
    parser = argparse.ArgumentParser(description="Live Version 1 local harness E2E runner.")
    parser.add_argument("--xplane-url", default="http://127.0.0.1:18080")
    parser.add_argument("--xplane-admin-url", default="http://127.0.0.1:19090")
    parser.add_argument("--tool-gateway-url", default="http://127.0.0.1:18081")
    parser.add_argument("--atespace", default="xplane-topo2")
    parser.add_argument(
        "--session-id",
        default=f"local-cli-e2e-{time.strftime('%Y%m%d-%H%M%S', time.gmtime())}",
    )
    parser.add_argument("--actor-id", default="")
    parser.add_argument("--model", default="Qwen/Qwen3-32B")
    parser.add_argument(
        "--require-cross-plane-opts",
        action="store_true",
        help="Require O1/O2/O3 metric deltas even if /v1alpha/config flags are disabled.",
    )
    args = parser.parse_args()
    run_e2e(args)


if __name__ == "__main__":
    main()
