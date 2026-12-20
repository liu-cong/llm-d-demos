# Cloud-Hosted Always-On Sandboxed Agent

> **Status:** Experimental | **Capabilities:** `session-aware-routing`, `precise-prefix-cache-routing`, `agentic-api`, `pod-snapshot` | **Modes:** Live Cluster (Reference Environment)

An interactive cloud-hosted coding agent stack composed from five off-the-shelf building blocks (a pluggable frontend from **Google ADK Web**, **kagent**, or **LibreChat (MIT)**, **Agent Substrate**, unmodified **Hermes Agent** and **OpenCode** harnesses, **`llm-d-router` + `vLLM`**, and **Prometheus + Grafana**) bridged by a headless Python **Session Router** (`session-router/server.py`). Each chat gets an isolated gVisor sandbox that automatically suspends to `0 vCPU / 0 GiB RAM` on user inactivity and resumes transparently on the next message.

![Cloud-Hosted Always-On Sandboxed Agent Architecture](docs/images/architecture_blog1_always_on.png)

## Overview

- **What it demonstrates:**
  - **Unmodified coding harnesses in per-session sandboxes:** Runs stock Hermes Agent or OpenCode inside isolated `2 vCPU / 4 GiB` Agent Substrate gVisor sandboxes with centralized egress policy enforcement (`egress-policy.yaml`) and SPIFFE mTLS ingress (`atenet-router`).
  - **Zero-UI-fork front door (`session-router/server.py`):** Exposes OpenAI-compatible `GET /v1/models` (discovering Agent Substrate `ActorTemplate`s) and `POST /v1/chat/completions`, deterministically binding each frontend session (`X-Session-Id`) to `agent-<sha256[:32]>` and translating `agent.tool.progress` / `hermes.tool.progress` SSE frames into Markdown deltas.
  - **Automatic idle suspend and transparent on-demand resume (`IdleSuspender`):** Suspends idle `RUNNING` actors with `inflight == 0` after `IDLE_TIMEOUT_SECONDS` (default `60 s`) using race-free per-actor locking. When using LibreChat, past transcripts live in MongoDB (`mongodb-data` PVC) so browsing history causes zero sandbox wakes. On the next message, `session-router` retries transient `503`/`504` wake responses while `atenet-router` restores the memory-faithful gVisor snapshot.
  - **Self-hosted open-weight inference via `llm-d`:** Routes multi-turn agent inference through `llm-d` prefix-cache-aware routing, tiered KV caching, and session-aware priority flow control (`x-llm-d-inference-objective`).
  - **Symmetric pluggable frontends (`frontends/`):** Supports **Google ADK Web** (`frontends/adk-web/`, `FRONTEND=adk-web`), **kagent** (`frontends/kagent/`, `FRONTEND=kagent`), and **LibreChat (MIT)** (`frontends/librechat/`, `FRONTEND=librechat`) with no default preference. `deploy/deploy.sh` requires an explicit `--frontend` and always deploys `deploy/session-router.yaml` alongside only the chosen frontend.
- **Upstream guides & prerequisites:**
  - [Shared Upstream Prerequisites](../../shared/docs/upstream-prerequisites.md)
  - [Agent Substrate Guide](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate) ([modelserver](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver), [router](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router), [manifests](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/manifests))
  - [Agent Substrate Control Plane (`agent-substrate/substrate`)](https://github.com/agent-substrate/substrate) and [GKE Substrate Setup (`ai-on-gke/substrate-gke`)](https://github.com/ai-on-gke/substrate-gke)
  - [Precise Prefix Cache Routing](https://github.com/llm-d/llm-d/tree/main/guides/precise-prefix-cache-routing)
  - [Optimized Baseline](https://github.com/llm-d/llm-d/tree/main/guides/optimized-baseline)

## Repository Structure

| Path | Role | Scope |
| :--- | :--- | :--- |
| `Makefile` | Offline `verify`, `deploy`, and `teardown` targets | Demo metadata |
| `OWNERS` | Demo maintainers and approvers | Demo metadata |
| `README.md` | Architecture, prerequisites, and deployment guide | Demo metadata |
| `demo.yaml` | Catalog Schema v1 manifest | Demo metadata |
| `deploy/deploy.sh` | Idempotent installer (`--frontend adk-web\|kagent\|librechat`, `--dry-run`, `--teardown`, `SKIP_ROUTER=true`) | Part 1 base |
| `deploy/ax/` | Optional AX (`google/ax`) path: `session-router-ax.yaml`, `hermes-workerpool.yaml.tmpl`, `hermes-ax-template.yaml.tmpl`, `gateway.yaml.tmpl`, and [setup guide](deploy/ax/README.md) | AX path |
| `deploy/grafana-always-on-agent-dashboard.json` | Grafana dashboard for prefix cache hit rate, TTFT, and actor states | Part 1 base |
| `deploy/session-router.yaml` | Shared headless `session-router` ServiceAccount, Deployment, and Service | Part 1 base |
| `session-router/` | OpenAI-compatible session router (`server.py`), `Dockerfile`, and `test_server.py` | Part 1 base |
| `frontends/adk-web/` | Google ADK Web `BaseAgent` wrapper (`always_on_agent/`), `Dockerfile`, and `adk-web.yaml` | Frontend (adk-web) |
| `frontends/kagent/` | CNCF `kagent` A2A v0.3 bridge (`a2a_bridge.py`), Helm `values.yaml` overlay, and `kagent-agent.yaml` | Frontend (kagent) |
| `frontends/librechat/` | LibreChat endpoint `ConfigMap` (`librechat-config.yaml`) layered onto shared base | Frontend (librechat) |
| `docs/images/` | Architecture diagram and end-to-end UI screenshots | Benchmarks & docs |
| `../../shared/deploy/lib.sh` | Shared `require_frontend`, `render_template`, `install_kagent_helm`, and `normalize_image_registry` helpers | Shared (../../shared/) |
| `../../shared/docs/upstream-prerequisites.md` | Canonical checklist for upstream `llm-d`, `substrate`, and `substrate-gke` | Shared (../../shared/) |
| `../../shared/frontends/kagent/values-base.yaml` | Shared `kagent` `v0.10.7` Helm values with bundled Postgres and stock agents disabled | Shared (../../shared/) |
| `../../shared/frontends/librechat/base.yaml` | Shared MongoDB PVC/Deployment/Service and LibreChat Deployment/Service | Shared (../../shared/) |

## Live Cluster Deployment & Reference Environment

The live manifests deploy the shared **`session-router`** (`deploy/session-router.yaml`) plus the single explicitly selected frontend from `frontends/` (`adk-web`, `kagent`, or `librechat`) onto a Kubernetes cluster already running Agent Substrate and the upstream `llm-d` `agent-substrate` inference stack (see [Shared Upstream Prerequisites](../../shared/docs/upstream-prerequisites.md)).

| Field | Reference Environment |
| :--- | :--- |
| Platform | GKE 1.37+ with Agent Substrate (`ate-api`, `atenet-router`, `atenet-egress`, gVisor `runsc`) |
| Accelerators | NVIDIA H100 / A100-80GB GPUs (`2x TP=2` upstream default; optional TPU v7x GKE overlay) |
| Serving Engine | `vLLM` (`OffloadingConnector` Host-DRAM KV offload) behind `llm-d` EPP (`agent-substrate-epp`) |
| Model | `Qwen/Qwen3-32B` |

### Prerequisites

In your target namespace (`llm-d-agent-substrate` by default):

1. **Upstream `llm-d` Model Server ([`guides/agent-substrate/modelserver`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver)):** Deploy the upstream `agent-substrate` modelserver recipe (`Qwen/Qwen3-32B`, `2x TP=2` H100/A100-80GB default with `OffloadingConnector` Host-DRAM KV offload and `--max-model-len=65536`; optional TPU v7x GKE overlay).
2. **Upstream `llm-d` Router ([`guides/agent-substrate/router`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router)):** Deploy the upstream `agent-substrate.values.yaml` router recipe (`agent-identity`, `session-affinity-scorer`, `prefix-cache-scorer`, `token-load-scorer`, and 3-band `flowControl`), exposing `http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80/v1` (or `http://agent-substrate-epp.<namespace>.svc.cluster.local:80/v1`) as `LLMD_BASE_URL` / `MODEL_BASE_URL` in your Agent Substrate `ActorTemplate`.
3. **Egress & Actor Templates ([`guides/agent-substrate/manifests`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/manifests)):** Ensure your target `ActorTemplate` (`hermes`, `opencode`, or a custom template in atespace `agent-hermes-interactive`) exists, create Secret `hermes-api-key` (`HERMES_API_KEY`) when using the Hermes harness, and create ConfigMap `interactive-egress-policy` (`egress-policy.yaml`) from upstream's `hermes-egress-policy.yaml.tmpl` (which uses `${LLMD_HOST}` rather than shipping a literal `egress-policy.yaml`):
   ```bash
   LLMD_HOST="agent-substrate-epp.${LLMD_NAMESPACE:-llm-d-agent-substrate}.svc.cluster.local"
   sed "s/\${LLMD_HOST}/${LLMD_HOST}/g" /path/to/llm-d/guides/agent-substrate/manifests/hermes-egress-policy.yaml.tmpl > /tmp/egress-policy.yaml
   kubectl -n "${NAMESPACE}" create configmap interactive-egress-policy --from-file=egress-policy.yaml=/tmp/egress-policy.yaml
   ```
4. *(When `FRONTEND=librechat`)* Secret `librechat-secrets` containing `CREDS_KEY`, `CREDS_IV`, `JWT_SECRET`, and `JWT_REFRESH_SECRET` (for example: `kubectl -n llm-d-agent-substrate create secret generic librechat-secrets --from-literal=CREDS_KEY=$(openssl rand -hex 32) --from-literal=CREDS_IV=$(openssl rand -hex 16) --from-literal=JWT_SECRET=$(openssl rand -hex 32) --from-literal=JWT_REFRESH_SECRET=$(openssl rand -hex 32)`).
5. **Agent Substrate Access & SPIFFE Allowlist ([`ai-on-gke/substrate-gke`](https://github.com/ai-on-gke/substrate-gke)):** Label the namespace `ate.dev/api-access=true`, grant `editor` on `${INTERACTIVE_ATESPACE}` to `user:system:serviceaccount:<namespace>:session-router`, and include `spiffe://cluster.local/ns/<namespace>/sa/session-router` in `atenet-router`'s `--ingress-allowed-spiffe-ids` allowlist.
6. **Container Images:** Build and push `session-router/Dockerfile` (and `frontends/adk-web/Dockerfile` when deploying `adk-web`) to `${IMAGE_REGISTRY}`:
   ```bash
   export IMAGE_REGISTRY="your-registry.example.com/your-project/llmd-demos"
   docker build -f session-router/Dockerfile -t "${IMAGE_REGISTRY}/session-router:latest" session-router
   # Required when deploying FRONTEND=adk-web:
   docker build -f frontends/adk-web/Dockerfile -t "${IMAGE_REGISTRY}/always-on-adk-web:latest" frontends/adk-web
   ```

### Deploy (Explicit `--frontend` Required)

`deploy/deploy.sh` requires `--frontend <adk-web|kagent|librechat>` (or `FRONTEND=...`) with no default, and deploys `deploy/session-router.yaml` alongside ONLY the selected frontend. Both `INTERACTIVE_ATESPACE` and `ACTOR_TEMPLATE` default to `agent-hermes-interactive` and `hermes` (matching the upstream `hermes` and `opencode` templates in `agent-hermes-interactive`); override either symmetrically for your chosen harness:

```bash
export IMAGE_REGISTRY="your-registry.example.com/your-project/llmd-demos"
export NAMESPACE="llm-d-agent-substrate"
# Defaults: INTERACTIVE_ATESPACE=agent-hermes-interactive ACTOR_TEMPLATE=hermes
# Symmetric upstream template examples in agent-hermes-interactive:
#   export INTERACTIVE_ATESPACE=agent-hermes-interactive ACTOR_TEMPLATE=hermes
#   export INTERACTIVE_ATESPACE=agent-hermes-interactive ACTOR_TEMPLATE=opencode
```

- **Google ADK Web (`2.16.1`, `BaseAgent` wrapper, `FRONTEND=adk-web`):** `frontends/adk-web/always_on_agent/agent.py` wraps `session-router` (`ctx.session.id -> X-Session-Id`) inside a `BaseAgent` packaged in `frontends/adk-web/Dockerfile` and deployed via `frontends/adk-web/adk-web.yaml`:
  ```bash
  ./deploy/deploy.sh --frontend adk-web --dry-run
  make -C demos/always-on-sandboxed-agent deploy FRONTEND=adk-web
  kubectl -n "${ADK_NAMESPACE:-$NAMESPACE}" port-forward svc/adk-web 8083:8000
  # Open http://localhost:8083/dev-ui/
  ```
- **kagent (`v0.10.7`, A2A BYO Agent CR + Helm, `FRONTEND=kagent`):** `frontends/kagent/a2a_bridge.py` translates A2A v0.3 JSON-RPC (`message/send`, `message/stream`, `contextId -> X-Session-Id`) into OpenAI calls against `session-router`, deployed via `../../shared/frontends/kagent/values-base.yaml`, `frontends/kagent/values.yaml`, and `frontends/kagent/kagent-agent.yaml`:
  ```bash
  ./deploy/deploy.sh --frontend kagent --dry-run
  make -C demos/always-on-sandboxed-agent deploy FRONTEND=kagent
  kubectl -n "${KAGENT_NAMESPACE:-kagent}" port-forward svc/kagent-ui 8082:8080
  # Open http://localhost:8082
  ```
- **LibreChat (MIT, `FRONTEND=librechat`):** `frontends/librechat/librechat-config.yaml` + `../../shared/frontends/librechat/base.yaml` deploys LibreChat (`ghcr.io/danny-avila/librechat:latest`) + MongoDB (`mongodb-data` PVC) + `librechat-config` ConfigMap forwarding `X-Session-Id: {{LIBRECHAT_BODY_CONVERSATIONID}}` to `http://session-router:8090/v1`:
  ```bash
  ./deploy/deploy.sh --frontend librechat --dry-run
  make -C demos/always-on-sandboxed-agent deploy FRONTEND=librechat
  kubectl -n "${NAMESPACE}" port-forward svc/librechat 3080:3080
  # Open http://localhost:3080
  ```
  On first visit, register an account, then pick **Always-On Agent** -> **`hermes`** (or your configured `ACTOR_TEMPLATE`, such as `opencode`) from the top model selector before chatting.

### Observability (Grafana Dashboard)

If your cluster runs Grafana alongside Prometheus (for example via `kube-prometheus-stack` or another Prometheus/Grafana instance scraping `vLLM` and Agent Substrate metrics), import [`deploy/grafana-always-on-agent-dashboard.json`](deploy/grafana-always-on-agent-dashboard.json):

1. Open your Grafana UI and go to **Dashboards -> Import -> Upload dashboard JSON file**, selecting `demos/always-on-sandboxed-agent/deploy/grafana-always-on-agent-dashboard.json` (or mount it as a `ConfigMap` labeled `grafana_dashboard: "1"` for sidecar auto-provisioning).
2. Select your Prometheus datasource and verify the `$namespace` and `$atespace` template variables match `${NAMESPACE}` and `${INTERACTIVE_ATESPACE}` (`agent-hermes-interactive` by default) to monitor `vLLM` prefix cache hit rate, TTFT, and Agent Substrate actor states.

### AX Path (`CONTROLLER=ax`, Recommended)

[AX (`google/ax`)](https://github.com/google/ax) can manage each chat sandbox's lifecycle in place of direct `kubectl ate` calls, while keeping the same `llm-d` (`Qwen/Qwen3-32B` + `agent-substrate-epp`) inference stack and symmetric frontends (`adk-web`, `kagent`, `librechat`). The original Agent Substrate path above stays the default (`CONTROLLER=substrate`).

**Why use AX:**

- **Declarative Task and Gateway lifecycle (`ax.io/v1alpha1`):** Replaces imperative per-actor `kubectl ate create actor` and `kubectl ate create egress-policy` subprocesses with declarative `Task` (`ax apply`, `ax resume task`, `ax suspend task`) and `Gateway` objects.
- **Task-scoped runtime and egress binding:** Each chat session binds `spec.profile.ateTemplate`, `spec.gateway` (`llmd-egress`), `spec.commands`, and `spec.env` directly on its `Task`, removing per-actor `interactive-egress-policy` ConfigMap management.
- **Isolated privilege-dropped execution (`ax-runner`):** `ax-runner` handles port `80` `/readyz` wake probes and Task pushes while dropping privileges to UID/GID `1000` with a durable `/workspace`, keeping the agent HTTP server isolated on port `8080` via `atenet-router` HTTP `CONNECT` (`:8444`).
- **Zero-change frontend and `llm-d` compatibility:** Works across all three pluggable frontends via `SKIP_ROUTER=true ./deploy/deploy.sh --frontend <adk-web|kagent|librechat>` and preserves `llm-d` prefix-cache-aware routing.

![AX path architecture](docs/images/architecture_blog1_ax.svg)

Once the upstream cluster, `llm-d` model server (`Qwen/Qwen3-32B`), and Agent Substrate (`v1.0.1`) prerequisites above are running, follow [`deploy/ax/README.md`](deploy/ax/README.md) for AX-specific installation, deployment, two-turn suspend/resume smoke testing, and cleanup.

## Architecture

1. **Symmetric Frontends (`frontends/adk-web/`, `frontends/kagent/`, `frontends/librechat/`):** **Google ADK Web**, **kagent**, and **LibreChat (MIT)** attach symmetrically to `http://session-router:8090/v1` over standard OpenAI or A2A protocols without forking any UI.
2. **Headless Session Router (`deploy/session-router.yaml`, `session-router/server.py`):** Maps `GET /v1/models` to `kubectl ate get actor-templates` (15 s cache), binds each `(X-Session-Id, ActorTemplate)` pair to `agent-<sha256[:32]>`, provisions actors and egress policies on first turn, forwards requests to `atenet-router` over SPIFFE mTLS, streams SSE tool progress as Markdown, and runs `IdleSuspender` every `5 s` to suspend actors inactive beyond `60 s`.
3. **Agent Substrate + Unmodified Harnesses:** Runs stock Hermes Agent or OpenCode inside per-session gVisor sandboxes (`SNAPSHOT_FIDELITY_MEMORY` checkpoint/restore) with `atenet-egress` policy enforcement.
4. **`llm-d-router` + `vLLM`:** Serves open-weight models with prefix-cache-aware routing, tiered KV cache offloading, and traffic objectives (`x-llm-d-inference-objective`).

For cross-plane optimization *during* active multi-turn sessions (mid-LLM sandbox suspension and mid-tool KV cache offload/prewarm), see the companion Part 2 demo `demos/cross-plane-always-on-agent/`.

## Cleanup

Remove the selected frontend and shared `session-router` workloads from your cluster namespace:

```bash
make -C demos/always-on-sandboxed-agent teardown FRONTEND=adk-web
# Or FRONTEND=kagent / FRONTEND=librechat
```
