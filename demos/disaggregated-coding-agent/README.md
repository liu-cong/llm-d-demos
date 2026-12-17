# Disaggregated Coding Agent (Topology 2)

> **Status:** Experimental | **Capabilities:** `session-aware-routing`, `precise-prefix-cache-routing`, `agentic-api`, `pod-snapshot` | **Modes:** Live Cluster (Reference Environment)

A purely declarative **Topology 2 (disaggregated split-plane)** coding agent demo with **zero custom Go services**. Unmodified local CLI harnesses (**OpenCode**, **Codex CLI**) and cloud multi-user frontends (**LibreChat** default, **`google/adk-web`**, and **`kagent`**) point their OpenAI-compatible inference directly at upstream **`llm-d` EPP** (`http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80/v1`) and their tool plane directly at upstream **[`agent-substrate/env`](https://github.com/agent-substrate/env) (`ate-env`)** native Streamable HTTP MCP (`POST /v1alpha/envs/{id}/mcp`).

## Overview

- **What it demonstrates:**
  - **Decoupled Brain and Hands with Zero Custom Gateways:** Moving the agent harness outside the gVisor container eliminates outbound TCP socket drops during checkpoint/restore and decouples GPU inference scaling from sandbox compute using only upstream `llm-d` + `ate-env` primitives.
  - **Native `ate-env` Streamable HTTP MCP (`POST /v1alpha/envs/{id}/mcp`):** `ate-env-api` (default service `http://ate-env-api.ate-env.svc.cluster.local:7777`) exposes `shell`, `read_file`, and `write_file` directly over Streamable HTTP MCP backed by isolated Agent Substrate gVisor actors (`ate-env-guest`).
  - **Stage 1 - Local CLI harness (`local-harness/`):** Unmodified local OpenCode (`opencode.json`) or Codex CLI (`codex-config.toml`) connects via `kubectl port-forward` directly to `agent-substrate-epp` (`http://127.0.0.1:18080/v1`) and `ate-env-api` (`http://127.0.0.1:18081/v1alpha/envs/topo2-sandbox/mcp`).
  - **Stage 2 - Cloud multi-user frontends (`deploy/`, `frontends/`):**
    - **LibreChat (MIT, default):** Stock `ghcr.io/danny-avila/librechat:latest` + MongoDB wired via `librechat.yaml` custom OpenAI endpoint (`${EPP_URL}/v1`, `X-Session-Id: {{LIBRECHAT_BODY_CONVERSATIONID}}`) and native `mcpServers` (`type: streamable-http` -> `${ATE_ENV_URL}/v1alpha/envs/${ENV_ID}/mcp`).
    - **Google ADK Web (Apache-2.0):** Native ADK `LlmAgent` (`frontends/adk-web/topo2_agent/agent.py`) calling `llm-d` EPP via `LiteLlm` and attaching `MCPToolset` (`StreamableHTTPConnectionParams`) directly to `${ATE_ENV_URL}/v1alpha/envs/${ENV_ID}/mcp`.
    - **kagent (CNCF Sandbox, Apache-2.0):** Declarative `ModelConfig` (`${EPP_URL}/v1`), `RemoteMCPServer` (`STREAMABLE_HTTP` -> `${ATE_ENV_URL}/v1alpha/envs/${ENV_ID}/mcp`), and `Agent` CR (`frontends/kagent/kagent-topo2-agent.yaml`).
- **Upstream guides & repos:**
  - [Agent Substrate](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate) ([modelserver](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver), [router](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router))
  - [Agent Substrate Environment (`ate-env`)](https://github.com/agent-substrate/env)
  - [Precise Prefix Cache Routing](https://github.com/llm-d/llm-d/tree/main/guides/precise-prefix-cache-routing)
  - [Optimized Baseline](https://github.com/llm-d/llm-d/tree/main/guides/optimized-baseline)

### Live Multi-Frontend Screenshots

| LibreChat (Default) | Google ADK Web | kagent (A2A) |
| :---: | :---: | :---: |
| ![LibreChat E2E](docs/images/e2e_topo2_librechat.png) | ![ADK Web E2E](docs/images/e2e_topo2_adk_web.png) | ![kagent E2E](docs/images/e2e_topo2_kagent.png) |

## Live Cluster Deployment & Reference Environment

| Field | Reference Environment |
| :--- | :--- |
| Platform | GKE 1.32+ with Agent Substrate (`ate-env`, `ate-api`, `atenet-router`, gVisor `runsc`) |
| Accelerators | NVIDIA A100-SXM4-40GB GPUs |
| Serving Engine | `vLLM` behind `llm-d-router` |
| Model | `Qwen/Qwen3-32B` |

### Prerequisites

1. Deploy the upstream `llm-d` `agent-substrate` inference stack (referenced directly with zero duplicated modelserver or router YAMLs):
   - **Model server:** [guides/agent-substrate/modelserver](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver) (`Qwen/Qwen3-32B`, `2x TP=2` H100/A100-80GB default with `OffloadingConnector` Host-DRAM offload; optional TPU v7x GKE overlay). The Reference Environment table above reflects the `8x NVIDIA A100-SXM4-40GB` cluster used in our live captures.
   - **Router:** [guides/agent-substrate/router](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router) (`agent-substrate.values.yaml` enabling `agent-identity`, `session-affinity-scorer`, `prefix-cache-scorer`, and `flowControl`, exposing `http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80/v1`, which matches `deploy/deploy.sh`'s default `EPP_URL`).
2. Install Agent Substrate and [`agent-substrate/env`](https://github.com/agent-substrate/env) (`ate-env-api` on port `7777` in namespace `ate-env`, plus `default-template`), then create the sandbox environment:
   ```bash
   go install github.com/agent-substrate/env/cmd/ate-env@latest
   kubectl-ate create atespace ate-env
   kubectl-ate create access-policy -a ate-env -f - <<'EOF'
   bindings:
     - role: editor
       members:
         - user:system:serviceaccount:ate-env:default
   EOF
   ate-env manifest --api-image "${ATE_ENV_API_IMAGE}" --worker-image "${ATEWORKER_GVISOR_IMAGE}" | kubectl apply -f -
   ate-env manifest template --snapshots-bucket "${SNAPSHOTS_BUCKET}" | kubectl-ate create actor-template -f -
   kubectl -n ate-env port-forward svc/ate-env-api 7777:7777 &
   ate-env create "${ENV_ID:-topo2-sandbox}"
   ```
3. Required environment variables (no hardcoded registries or personal namespaces):
   ```bash
   export IMAGE_REGISTRY="your-registry.example.com/your-project/llmd-demos"
   export NAMESPACE="topo2-agent"
   export ENV_ID="topo2-sandbox"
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

# Deploy default frontend (LibreChat + MongoDB -> EPP + ate-env MCP)
make -C demos/disaggregated-coding-agent deploy
kubectl -n "${NAMESPACE}" port-forward svc/librechat-topo2 3080:3080

# Or deploy Google ADK Web or kagent
make -C demos/disaggregated-coding-agent deploy FRONTEND=adk-web
make -C demos/disaggregated-coding-agent deploy FRONTEND=kagent
```

### Run Stage 1 Local CLI Harness

Point local `OpenCode` (`local-harness/opencode.json`) or `Codex CLI` (`local-harness/codex-config.toml`) at port-forwarded `agent-substrate-epp` (`127.0.0.1:18080`) and `ate-env-api` (`127.0.0.1:18081`):

```bash
kubectl -n llm-d-agent-substrate port-forward --address 127.0.0.1 svc/agent-substrate-epp 18080:80 &
kubectl -n ate-env port-forward --address 127.0.0.1 svc/ate-env-api 18081:7777 &
# See local-harness/README.md for OpenCode and Codex CLI launch commands
```

## Architecture

```text
Stage 1 (Local CLI):  OpenCode / Codex CLI (native OpenAI + native remote MCP)
Stage 2 (Cloud UIs):  LibreChat (MIT) | google/adk-web | kagent
                       /                                      \
                      v                                        v
      agent-substrate-epp (:80/v1)                  ate-env-api (:7777)
                  |                                  POST /v1alpha/envs/{id}/mcp
                  v                                            |
                vLLM                                           v
                                               atenet-router -> gVisor actor (ate-env-guest)
```

- `deploy/00-namespace-and-pool.yaml`: Creates `${NAMESPACE}` and fixed-capacity 4-slot `topo2-gvisor-pool` (`WorkerPool`).
- `deploy/01-librechat.yaml`: Stock LibreChat + MongoDB configured with `librechat.yaml` pointing custom OpenAI inference to `${EPP_URL}/v1` and `mcpServers` (`streamable-http`) to `${ATE_ENV_URL}/v1alpha/envs/${ENV_ID}/mcp`.
- `frontends/adk-web/`: Minimal Python `LlmAgent` using `LiteLlm` (`${EPP_URL}/v1`) and `MCPToolset` (`StreamableHTTPConnectionParams` -> `${ATE_ENV_URL}/v1alpha/envs/${ENV_ID}/mcp`).
- `frontends/kagent/`: Declarative `ModelConfig`, `RemoteMCPServer`, and `Agent` CRs connecting `kagent` directly to `${EPP_URL}/v1` and `${ATE_ENV_URL}/v1alpha/envs/${ENV_ID}/mcp`.
- `local-harness/`: Drop-in `opencode.json` and `codex-config.toml` configs with zero local bridge scripts.

Part 2 (`demos/cross-plane-disaggregated-agent/`) adds the custom Go cross-plane optimization services (`infer-gateway`, `tool-executor`, `exec-actor`, `xplane`) for `O1` mid-LLM actor suspend, `O2` Frame-1 pre-warming, `O3` stateless tool pod routing, `O4` proactive KV prefetch, and live GKE fixed-capacity benchmarks.

## Cleanup

```bash
make -C demos/disaggregated-coding-agent teardown FRONTEND=librechat
# Or for adk-web / kagent:
make -C demos/disaggregated-coding-agent teardown FRONTEND=adk-web
make -C demos/disaggregated-coding-agent teardown FRONTEND=kagent
```
