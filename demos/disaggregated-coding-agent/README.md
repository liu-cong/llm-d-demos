# Disaggregated Coding Agent (Topology 2)

> **Status:** Experimental | **Capabilities:** `session-aware-routing`, `precise-prefix-cache-routing`, `agentic-api`, `pod-snapshot` | **Modes:** Live Cluster (Reference Environment)

An end-to-end **Topology 2 (disaggregated split-plane)** coding agent demo where the agent reasoning loop ("Brain") runs outside the sandbox and dispatches inference and tool calls directly to **`infer-gateway`** (`llm-d` + `llm-d-async:v1.1.0` over Cloud Pub/Sub) and **`tool-executor`** (**Agent Substrate** gVisor actors, "Hands"). Supports both **Stage 1 local CLI harnesses** (OpenCode, Codex CLI, and `local-harness/local_agent_cli.py` over MCP stdio) and **Stage 2 cloud multi-user frontends** (**LibreChat** default, **`google/adk-web`**, and **`kagent`**).

## Overview

- **What it demonstrates:**
  - **Decoupled Brain and Hands:** Moving the agent harness outside the gVisor container eliminates outbound TCP socket drops during checkpoint/restore and decouples GPU inference scaling from sandbox compute.
  - **Dual-mode `llm-d` inference adapter (`infer-gateway/`):** Bridges OpenAI `/v1/chat/completions` and async `POST /v1/inference/background` requests to `ghcr.io/llm-d/llm-d-async:v1.1.0` over GCP Cloud Pub/Sub (`PubSubRequest` / `ResultMessage`) and supports direct SSE streaming from `llm-d-router`.
  - **Stage 1 - Local CLI harness (`local-harness/`):** Unmodified local OpenCode, Codex CLI, or `local_agent_cli.py` clients connect via `kubectl port-forward` to `infer-gateway` and `local-harness/mcp_bridge.py` (MCP JSON-RPC 2.0 over stdio or HTTP -> `topo2-chat-gateway` -> `tool-executor`) to execute shell and file tools inside remote gVisor actors (`topo2-exec-actor`).
  - **Stage 2 - Cloud multi-user frontends (`chat-gateway/`, `frontends/`):**
    - **LibreChat (MIT, default):** Stock `ghcr.io/danny-avila/librechat:latest` + MongoDB wired via `librechat.yaml` (`X-Session-Id: {{LIBRECHAT_BODY_CONVERSATIONID}}`) to `topo2-chat-gateway` (`infer-gateway` + `tool-executor`).
    - **Google ADK Web (Apache-2.0):** Native ADK `LlmAgent` (`frontends/adk-web/topo2_agent/agent.py`) calling `llm-d` via LiteLLM and dispatching async `tool-executor` tools.
    - **kagent (CNCF Sandbox, Apache-2.0):** Declarative `Agent` CR (`frontends/kagent/kagent-topo2-agent.yaml`) connected to `topo2-chat-gateway`'s OpenAI and A2A v0.3 endpoints.
- **Upstream guides:**
  - [Agent Substrate](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate) ([modelserver](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver), [router](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router))
  - [Precise Prefix Cache Routing](https://github.com/llm-d/llm-d/tree/main/guides/precise-prefix-cache-routing)
  - [Optimized Baseline](https://github.com/llm-d/llm-d/tree/main/guides/optimized-baseline)

### Live Multi-Frontend Screenshots

| LibreChat (Default) | Google ADK Web | kagent (A2A) |
| :---: | :---: | :---: |
| ![LibreChat E2E](docs/images/e2e_topo2_librechat.png) | ![ADK Web E2E](docs/images/e2e_topo2_adk_web.png) | ![kagent E2E](docs/images/e2e_topo2_kagent.png) |

## Live Cluster Deployment & Reference Environment

| Field | Reference Environment |
| :--- | :--- |
| Platform | GKE 1.32+ with Agent Substrate (`ate-api`, `atenet-router`, gVisor `runsc`), Cloud Pub/Sub, and `llm-d-async:v1.1.0` |
| Accelerators | NVIDIA A100-SXM4-40GB GPUs |
| Serving Engine | `vLLM` behind `llm-d-router` + `llm-d-async:v1.1.0` |
| Model | `Qwen/Qwen3-32B` |

### Prerequisites

1. Deploy the upstream `llm-d` `agent-substrate` inference stack (referenced directly with zero duplicated modelserver or router YAMLs):
   - **Model server:** [guides/agent-substrate/modelserver](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver) (`Qwen/Qwen3-32B`, `2x TP=2` H100/A100-80GB default with `OffloadingConnector` Host-DRAM offload; optional TPU v7x GKE overlay). The Reference Environment table above reflects the `8x NVIDIA A100-SXM4-40GB` cluster used in our live captures.
   - **Router:** [guides/agent-substrate/router](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router) (`agent-substrate.values.yaml` enabling `agent-identity`, `session-affinity-scorer`, `prefix-cache-scorer`, and `flowControl`, exposing `http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80/v1`, which matches `deploy/deploy.sh`'s default `EPP_URL`).
2. Install Agent Substrate (`ate-api`, `atenet-router`, gVisor node pool) and enable GKE Workload Identity (for `llm-d-async` Pub/Sub transport).
3. Required environment variables (no hardcoded project IDs or registries):
   ```bash
   export PROJECT_ID="your-gcp-project-id"
   export CLUSTER_NAME="your-gke-cluster"
   export IMAGE_REGISTRY="your-registry.example.com/your-project/llmd-demos"
   export NAMESPACE="topo2-agent"
   ```
4. For LibreChat (`FRONTEND=librechat`), create `librechat-secrets` in `${NAMESPACE}`:
   ```bash
   kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
   kubectl -n "${NAMESPACE}" create secret generic librechat-secrets \
     --from-literal=CREDS_KEY="$(openssl rand -hex 32)" \
     --from-literal=CREDS_IV="$(openssl rand -hex 16)" \
     --from-literal=JWT_SECRET="$(openssl rand -hex 32)" \
     --from-literal=JWT_REFRESH_SECRET="$(openssl rand -hex 32)"
   ```

### Deploy Stage 2 Cloud Frontends

```bash
# Preview rendered manifests offline for all 3 frontends
./demos/disaggregated-coding-agent/deploy/deploy.sh --frontend librechat --dry-run
./demos/disaggregated-coding-agent/deploy/deploy.sh --frontend adk-web --dry-run
./demos/disaggregated-coding-agent/deploy/deploy.sh --frontend kagent --dry-run

# Deploy default frontend (LibreChat + MongoDB + topo2-chat-gateway)
make -C demos/disaggregated-coding-agent deploy
kubectl -n "${NAMESPACE}" port-forward svc/librechat-topo2 3080:3080

# Or deploy Google ADK Web or kagent
make -C demos/disaggregated-coding-agent deploy FRONTEND=adk-web
make -C demos/disaggregated-coding-agent deploy FRONTEND=kagent
```

### Run Stage 1 Local CLI Harness

Point local `OpenCode` (`local-harness/opencode.json`), `Codex CLI` (`local-harness/codex-config.toml`), or `local_agent_cli.py` at port-forwarded `infer-gateway` and `topo2-chat-gateway`:

```bash
./demos/disaggregated-coding-agent/local-harness/run_local_harness_e2e.sh
```

## Architecture

```text
Stage 1 (Local CLI):  OpenCode / Codex / local_agent_cli.py + mcp_bridge.py (MCP stdio)
Stage 2 (Cloud UIs):  LibreChat (MIT) | google/adk-web | kagent -> topo2-chat-gateway
                       /                                        \
                      v                                          v
         infer-gateway (:8080)                          tool-executor (:8080)
                  |                                              |
                  v                                              v
      GCP Cloud Pub/Sub + llm-d-async               atenet-router (SPIFFE mTLS)
                  |                                              |
                  v                                              v
         llm-d EPP + vLLM                               topo2-gvisor-pool (exec-actor)
```

- `exec-actor/`: Go HTTP tool server (`--mode=actor`) running inside each Agent Substrate gVisor sandbox (`topo2-exec-actor`).
- `tool-executor/`: Asynchronous Go service dispatching stateful tool calls over SPIFFE mTLS via `atenet-router` and returning `202 Accepted` + TraceLab wait estimates.
- `infer-gateway/`: Go inference adapter supporting OpenAI `/v1/chat/completions` and async `/v1/inference/background` over `llm-d-async:v1.1.0` (Cloud Pub/Sub) and `llm-d` SSE endpoints.
- `chat-gateway/`: OpenAI-compatible and A2A v0.3 External Brain gateway driving multi-turn tool loops and deterministic per-session gVisor actor provisioning via `kubectl-ate`.
- `local-harness/`: Zero-dependency Python MCP JSON-RPC 2.0 bridge (`mcp_bridge.py`), OpenCode/Codex drop-in configs, and live E2E driver.

Part 2 (`demos/cross-plane-disaggregated-agent/`) introduces `xplane` with cross-plane optimizations (`O1` mid-LLM actor suspend, `O2` Frame-1 pre-warming, `O3` stateless tool pod routing, `O4` proactive KV prefetch) and live GKE fixed-capacity benchmarks layered on top of this demo.

## Cleanup

```bash
make -C demos/disaggregated-coding-agent teardown FRONTEND=librechat
# Or for adk-web / kagent:
make -C demos/disaggregated-coding-agent teardown FRONTEND=adk-web
make -C demos/disaggregated-coding-agent teardown FRONTEND=kagent
```
