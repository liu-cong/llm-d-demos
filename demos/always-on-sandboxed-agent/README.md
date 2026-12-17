# Cloud-Hosted Always-On Sandboxed Agent

> **Status:** Experimental | **Capabilities:** `session-aware-routing`, `precise-prefix-cache-routing`, `agentic-api`, `pod-snapshot` | **Modes:** Live Cluster (Reference Environment)

An interactive cloud-hosted coding agent stack composed from five off-the-shelf building blocks (**LibreChat (MIT)**, **Agent Substrate**, unmodified **Hermes Agent** and **OpenCode** harnesses, **`llm-d-router` + `vLLM`**, and **Prometheus + Grafana**) bridged by a thin `633`-line headless Python **Session Router** (`session-router/server.py`). Each chat gets an isolated gVisor sandbox that automatically suspends to `0 vCPU / 0 GiB RAM` on user inactivity and resumes transparently on the next message.

![Cloud-Hosted Always-On Sandboxed Agent Architecture](docs/images/architecture_blog1_always_on.png)

## Overview

- **What it demonstrates:**
  - **Unmodified coding harnesses in per-session sandboxes:** Runs stock Hermes Agent or OpenCode inside isolated `2 vCPU / 4 GiB` Agent Substrate gVisor sandboxes with centralized egress policy enforcement (`egress-policy.yaml`) and SPIFFE mTLS ingress (`atenet-router`).
  - **Zero-UI-fork front door (`session-router/server.py`):** Exposes OpenAI-compatible `GET /v1/models` (discovering Agent Substrate `ActorTemplate`s) and `POST /v1/chat/completions`, deterministically binding each LibreChat conversation (`X-Session-Id: {{LIBRECHAT_BODY_CONVERSATIONID}}`) to `agent-<sha256[:32]>` and translating `agent.tool.progress` / `hermes.tool.progress` SSE frames into Markdown deltas.
  - **Automatic idle suspend and transparent on-demand resume (`IdleSuspender`):** Suspends idle `RUNNING` actors with `inflight == 0` after `IDLE_TIMEOUT_SECONDS` (default `60 s`) using race-free per-actor locking, while LibreChat serves past transcripts from MongoDB (`mongodb-data` PVC) with zero sandbox wakes. On the next message, `session-router` retries transient `503`/`504` wake responses while `atenet-router` restores the memory-faithful gVisor snapshot.
  - **Self-hosted open-weight inference via `llm-d`:** Routes multi-turn agent inference through `llm-d` prefix-cache-aware routing, tiered KV caching, and session-aware priority flow control (`x-llm-d-inference-objective`).
  - **Symmetric pluggable frontends (`frontends/`):** Defaults to **LibreChat (MIT)** (`frontends/librechat/`, `FRONTEND=librechat`), with symmetric adapters for **Google ADK Web** (`frontends/adk-web/`, `FRONTEND=adk-web`) and **kagent** (`frontends/kagent/`, `FRONTEND=kagent`). `deploy/deploy.sh` always deploys `deploy/session-router.yaml` and only the chosen frontend.
- **Upstream guides:**
  - [Agent Substrate Guide](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate) ([modelserver](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver), [router](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router))
  - [Precise Prefix Cache Routing](https://github.com/llm-d/llm-d/tree/main/guides/precise-prefix-cache-routing)
  - [Optimized Baseline](https://github.com/llm-d/llm-d/tree/main/guides/optimized-baseline)

## Live Cluster Deployment & Reference Environment

The live manifests deploy the shared **`session-router`** (`deploy/session-router.yaml`) plus the single selected frontend from `frontends/` (`FRONTEND=librechat` by default, or `adk-web` / `kagent`) onto a Kubernetes cluster already running Agent Substrate and the upstream `llm-d` `agent-substrate` inference stack (referenced directly below without duplicating modelserver or router YAMLs).

| Field | Reference Environment |
| :--- | :--- |
| Platform | GKE 1.32+ with Agent Substrate (`ate-api`, `atenet-router`, `atenet-egress`, gVisor `runsc`) |
| Accelerators | NVIDIA H100 / A100-80GB GPUs (`2x TP=2` upstream default; optional TPU v7x GKE overlay) |
| Serving Engine | `vLLM` (`OffloadingConnector` Host-DRAM KV offload) behind `llm-d` EPP (`agent-substrate-epp`) |
| Model | `Qwen/Qwen3-32B` |

### Prerequisites

In your target namespace (`llm-d-agent-substrate` by default):

1. **Upstream `llm-d` Model Server ([`guides/agent-substrate/modelserver`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver)):** Deploy the upstream `agent-substrate` modelserver recipe (`Qwen/Qwen3-32B`, `2x TP=2` H100/A100-80GB default with `OffloadingConnector` Host-DRAM KV offload and `--max-model-len=65536`; optional TPU v7x GKE overlay).
2. **Upstream `llm-d` Router ([`guides/agent-substrate/router`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router)):** Deploy the upstream `agent-substrate.values.yaml` router recipe (`agent-identity`, `session-affinity-scorer`, `prefix-cache-scorer`, `token-load-scorer`, and 3-band `flowControl`), exposing `http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80/v1` (or `http://agent-substrate-epp.<namespace>.svc.cluster.local:80/v1`) as the `LLMD_BASE_URL` / `MODEL_BASE_URL` in your Agent Substrate `ActorTemplate`.
3. Secret `hermes-api-key` containing `HERMES_API_KEY`.
4. *(Default `FRONTEND=librechat` only)* Secret `librechat-secrets` containing `CREDS_KEY`, `CREDS_IV`, `JWT_SECRET`, and `JWT_REFRESH_SECRET` (for example: `kubectl -n llm-d-agent-substrate create secret generic librechat-secrets --from-literal=CREDS_KEY=$(openssl rand -hex 32) --from-literal=CREDS_IV=$(openssl rand -hex 16) --from-literal=JWT_SECRET=$(openssl rand -hex 32) --from-literal=JWT_REFRESH_SECRET=$(openssl rand -hex 32)`).
5. ConfigMap `interactive-egress-policy` containing `egress-policy.yaml`.
6. Namespace label `ate.dev/api-access=true`, an Agent Substrate access policy granting `editor` on `${INTERACTIVE_ATESPACE}` to `user:system:serviceaccount:<namespace>:session-router`, and `spiffe://cluster.local/ns/<namespace>/sa/session-router` in `atenet-router`'s `--ingress-allowed-spiffe-ids` allowlist.
7. Container image built from `session-router/Dockerfile` and pushed to your registry.

### Deploy (Configurable `FRONTEND`, Default: `librechat`)

`deploy/deploy.sh` always renders and applies `deploy/session-router.yaml` alongside ONLY the selected frontend (`FRONTEND=librechat|adk-web|kagent`, default `librechat`):

```bash
# Preview rendered Kubernetes manifests offline without touching the cluster
./deploy/deploy.sh --dry-run

# Deploy shared session-router + default LibreChat frontend (`frontends/librechat/librechat.yaml`)
export IMAGE_REPO="your-registry.example.com/your-project/llmd-demos"
export NAMESPACE="llm-d-agent-substrate"
make -C demos/always-on-sandboxed-agent deploy

# Port-forward LibreChat locally
kubectl -n "${NAMESPACE}" port-forward svc/librechat 3080:3080
# Open http://localhost:3080
```

Import `deploy/grafana-always-on-agent-dashboard.json` into Grafana to monitor `vLLM` prefix cache hit rate, TTFT, and Agent Substrate actor states.

### Symmetric Frontend Options (`frontends/`)

Because `session-router` speaks the standard OpenAI API, all three frontends are structured symmetrically under `frontends/` (`frontends/librechat/`, `frontends/adk-web/`, `frontends/kagent/`). Selecting `adk-web` or `kagent` deploys `deploy/session-router.yaml` plus only that frontend (without LibreChat or MongoDB):

- **LibreChat (MIT, default, `FRONTEND=librechat`):** `frontends/librechat/librechat.yaml` deploys LibreChat (`ghcr.io/danny-avila/librechat:latest`) + MongoDB (`mongodb-data` PVC) + `librechat-config` ConfigMap forwarding `X-Session-Id: {{LIBRECHAT_BODY_CONVERSATIONID}}` to `http://session-router:8090/v1`.
- **Google ADK Web (`2.16.1`, `BaseAgent` wrapper, `FRONTEND=adk-web`):** `frontends/adk-web/always_on_agent/agent.py` wraps `session-router` (`ctx.session.id -> X-Session-Id`) inside a `BaseAgent` deployed via `frontends/adk-web/adk-web.yaml`:
  ```bash
  ./deploy/deploy.sh --frontend adk-web --dry-run
  make -C demos/always-on-sandboxed-agent deploy FRONTEND=adk-web
  kubectl -n "${ADK_NAMESPACE:-$NAMESPACE}" port-forward svc/adk-web 8083:8000
  # Open http://localhost:8083/dev-ui/
  ```
- **kagent (`v0.10.7`, A2A BYO Agent CR + Helm, `FRONTEND=kagent`):** `frontends/kagent/hermes_a2a_bridge.py` translates A2A v0.3 JSON-RPC (`message/send`, `message/stream`, `contextId -> X-Session-Id`) into OpenAI calls against `session-router`, deployed via `frontends/kagent/values.yaml` and `frontends/kagent/kagent-agent.yaml`:
  ```bash
  ./deploy/deploy.sh --frontend kagent --dry-run
  make -C demos/always-on-sandboxed-agent deploy FRONTEND=kagent
  kubectl -n "${KAGENT_NAMESPACE:-kagent}" port-forward svc/kagent-ui 8082:8080
  ```

## Architecture

1. **Symmetric Frontends (`frontends/librechat/librechat.yaml`, `frontends/adk-web/`, `frontends/kagent/`):** Default **LibreChat (MIT)** (`ghcr.io/danny-avila/librechat:latest`) with official Helm chart and OIDC/SSO support owns chat transcripts in MongoDB (`mongodb-data` PVC) so browsing old threads never wakes suspended sandboxes, connecting to `http://session-router:8090/v1` via `librechat.yaml` `endpoints.custom` forwarding `X-Session-Id: {{LIBRECHAT_BODY_CONVERSATIONID}}`. **ADK Web** and **kagent** attach symmetrically to the same `session-router` service.
2. **Headless Session Router (`deploy/session-router.yaml`, `session-router/server.py`):** Maps `GET /v1/models` to `kubectl ate get actor-templates` (15 s cache), binds each `(X-Session-Id, ActorTemplate)` pair to `agent-<sha256[:32]>`, provisions actors and egress policies on first turn, forwards requests to `atenet-router` over SPIFFE mTLS, streams SSE tool progress as Markdown, and runs `IdleSuspender` every `5 s` to suspend actors inactive beyond `60 s`.
3. **Agent Substrate + Unmodified Harnesses:** Runs stock Hermes Agent or OpenCode inside per-session gVisor sandboxes (`SNAPSHOT_FIDELITY_MEMORY` checkpoint/restore) with `atenet-egress` policy enforcement.
4. **`llm-d-router` + `vLLM`:** Serves open-weight models with prefix-cache-aware routing, tiered KV cache offloading, and traffic objectives (`x-llm-d-inference-objective`).

For cross-plane optimization *during* active multi-turn sessions (mid-LLM sandbox suspension and mid-tool KV cache offload/prewarm), see the companion Part 2 demo `demos/cross-plane-always-on-agent/`.

## Cleanup

Remove the selected frontend and shared `session-router` workloads from your cluster namespace:

```bash
make -C demos/always-on-sandboxed-agent teardown
# Or for a specific frontend:
make -C demos/always-on-sandboxed-agent teardown FRONTEND=adk-web
```
