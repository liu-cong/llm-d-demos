# Stage 1: Local Native CLI Harness -> Remote Cloud Sandbox (`xplane-topo2`)

Run any unmodified local coding CLI (**OpenCode**, **Codex CLI**, or `local_agent_cli.py`) on your developer workstation with **zero web UI** while offloading:

- **LLM inference** to `xplane.xplane-topo2.svc:8080/v1/chat/completions` (Sync-to-Async bridge -> `infer-gateway` -> `llm-d-async:v1.1.0` / `llm-d-router` + `vLLM`).
- **Tool execution** over standard MCP JSON-RPC 2.0 (`mcp_bridge.py`) to `topo2-chat-gateway:8080/v1/tools/execute` -> `xplane:8080/v1/tools/execute` -> `tool-executor` -> isolated Agent Substrate gVisor actor (`topo2-exec-actor` over SPIFFE mTLS).

## Files

- `mcp_bridge.py`: Zero-dependency Python 3 MCP JSON-RPC 2.0 server (stdio + `--http` modes) exposing `run_sandbox_shell`, `read_sandbox_file`, `web_search_stateless` (or canonical `Bash`, `Read`, `WebSearch` with `--canonical-names`).
- `opencode.json`: Drop-in OpenCode config pointing at `http://127.0.0.1:18080/v1` + local stdio `mcp_bridge.py`.
- `codex-config.toml`: Drop-in Codex CLI config pointing at `http://127.0.0.1:18080/v1` + local stdio `mcp_bridge.py`.
- `local_agent_cli.py`: Zero-dependency multi-turn OpenAI + MCP stdio E2E client verifying live `xplane` sync-to-async inference and remote gVisor tool execution.
- `run_local_harness_e2e.sh`: Opens `kubectl port-forward` tunnels and runs `local_agent_cli.py` live against the cluster.
- `test_local_harness.py`: Offline `unittest` suite validating MCP JSON-RPC handshake, tool schemas, gateway forwarding, and error handling.

## Quickstart

```bash
# Run the offline unit tests
python3 -m unittest local-harness/test_local_harness.py

# Run the live E2E verification against your deployed cluster
./local-harness/run_local_harness_e2e.sh

# Or keep tunnels open for OpenCode / Codex CLI
kubectl -n "${NAMESPACE:-xplane-topo2}" \
  port-forward --address 127.0.0.1 svc/xplane 18080:8080 18090:9090 &
kubectl -n "${NAMESPACE:-xplane-topo2}" \
  port-forward --address 127.0.0.1 svc/topo2-chat-gateway 18081:8080 &
```
