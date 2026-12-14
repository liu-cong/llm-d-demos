# Cloud-Hosted Always-On Sandboxed Agent

> **Status:** Experimental | **Capabilities:** `session-aware-routing`, `precise-prefix-cache-routing`, `agentic-api`, `pod-snapshot` | **Modes:** Local Simulator + Live Cluster (Reference Environment)

An interactive cloud-hosted coding agent stack composed from five off-the-shelf building blocks (**Open WebUI**, **Agent Substrate**, unmodified **Hermes Agent** and **OpenCode** harnesses, **`llm-d-router` + `vLLM`**, and **Prometheus + Grafana**) bridged by a thin `633`-line headless Python **Session Router** (`session-router/server.py`). Each chat gets an isolated gVisor sandbox that automatically suspends to `0 vCPU / 0 GiB RAM` on user inactivity and resumes transparently on the next message.

![Cloud-Hosted Always-On Sandboxed Agent Architecture](docs/images/architecture_blog1_always_on.png)

## Overview

- **What it demonstrates:**
  - **Unmodified coding harnesses in per-session sandboxes:** Runs stock Hermes Agent or OpenCode inside isolated `2 vCPU / 4 GiB` Agent Substrate gVisor sandboxes with centralized egress policy enforcement (`egress-policy.yaml`) and SPIFFE mTLS ingress (`atenet-router`).
  - **Zero-UI-fork front door (`session-router/server.py`):** Exposes OpenAI-compatible `GET /v1/models` (discovering Agent Substrate `ActorTemplate`s) and `POST /v1/chat/completions`, deterministically binding each Open WebUI chat (`X-OpenWebUI-Chat-Id`) to `agent-<sha256[:8]>` and translating `agent.tool.progress` / `hermes.tool.progress` SSE frames into Markdown deltas.
  - **Automatic idle suspend and transparent on-demand resume (`IdleSuspender`):** Suspends idle `RUNNING` actors with `inflight == 0` after `IDLE_TIMEOUT_SECONDS` (default `60 s`) using race-free per-actor locking, while Open WebUI serves past transcripts from its own PVC with zero sandbox wakes. On the next message, `session-router` retries transient `503`/`504` wake responses while `atenet-router` restores the memory-faithful gVisor snapshot.
  - **Self-hosted open-weight inference via `llm-d`:** Routes multi-turn agent inference through `llm-d` prefix-cache-aware routing with `x-llm-d-inference-objective` headers.
- **Deep dive:** Read the full architectural walkthrough in [docs/blog_post_1_always_on_agent.md](docs/blog_post_1_always_on_agent.md).
- **Upstream guides:**
  - [Precise Prefix Cache Routing](https://github.com/llm-d/llm-d/tree/main/guides/precise-prefix-cache-routing)
  - [Optimized Baseline](https://github.com/llm-d/llm-d/tree/main/guides/optimized-baseline)

## Quickstart (Simulator)

Run the self-contained local simulator with no Kubernetes cluster or accelerators required (uses a local Python stdlib simulated sandbox actor and `session-router` in `LOCAL_DEMO_MODE=true`):

```bash
# From the repository root:
make sim DEMO=always-on-sandboxed-agent

# Or directly from this directory:
make -C demos/always-on-sandboxed-agent simulate
# Status & actor table: http://localhost:8090/
```

Try these steps once the simulator is running on `:8090`:

1. Check router status and simulated mode metadata: `curl -s http://localhost:8090/ | python3 -m json.tool`
2. List discovered harness templates: `curl -s http://localhost:8090/v1/models | python3 -m json.tool`
3. Send a streaming chat turn with an Open WebUI chat header and observe live tool-progress Markdown deltas:
   ```bash
   curl -N http://localhost:8090/v1/chat/completions \
     -H 'Content-Type: application/json' \
     -H 'X-OpenWebUI-Chat-Id: demo-chat-1' \
     -d '{"model":"hermes-interactive","stream":true,"messages":[{"role":"user","content":"Check repo status"}]}'
   ```
4. Inspect `GET http://localhost:8090/` to see the deterministic `agent-<hash>` entry transition to `RUNNING`, wait `IDLE_TIMEOUT_SECONDS` (or restart with `IDLE_TIMEOUT_SECONDS=10`), and confirm `IdleSuspender` transitions it to `SUSPENDED`.
5. Optionally pass `--with-webui` (`./scripts/simulate.sh --with-webui`) to connect stock Open WebUI on `http://localhost:3000`.

## Live Cluster Deployment & Reference Environment

The live manifests in `deploy/` deploy **Open WebUI** and **`session-router`** onto a Kubernetes cluster already running Agent Substrate and `llm-d`.

| Field | Reference Environment |
| :--- | :--- |
| Platform | GKE 1.32+ with Agent Substrate (`ate-api`, `atenet-router`, `atenet-egress`, gVisor `runsc`) |
| Accelerators | NVIDIA A100-SXM4-40GB GPUs |
| Serving Engine | `vLLM` behind `llm-d-router` |
| Model | `Qwen/Qwen3-32B` |

### Prerequisites

In your target namespace (`llm-d-agent-substrate` by default):

1. Secret `hermes-api-key` containing `HERMES_API_KEY`.
2. ConfigMap `interactive-egress-policy` containing `egress-policy.yaml`.
3. Namespace label `ate.dev/api-access=true`, an Agent Substrate access policy granting `editor` on `${INTERACTIVE_ATESPACE}` to `user:system:serviceaccount:<namespace>:session-router`, and `spiffe://cluster.local/ns/<namespace>/sa/session-router` in `atenet-router`'s `--ingress-allowed-spiffe-ids` allowlist.
4. Container image built from `session-router/Dockerfile` and pushed to your registry.

### Deploy

```bash
# Preview rendered Kubernetes manifests offline without touching the cluster
./deploy/deploy.sh --dry-run

# Deploy to your cluster
export IMAGE_REPO="your-registry.example.com/your-project/llmd-demos"
export NAMESPACE="llm-d-agent-substrate"
make -C demos/always-on-sandboxed-agent deploy

# Port-forward Open WebUI locally
kubectl -n "${NAMESPACE}" port-forward svc/open-webui 3000:8080
# Open http://localhost:3000
```

Import `deploy/grafana-always-on-agent-dashboard.json` into Grafana to monitor `vLLM` prefix cache hit rate, TTFT, and Agent Substrate actor states.

## Architecture

1. **Open WebUI (`deploy/open-webui-and-session-router.yaml`):** Owns chat transcripts on its own PVC (`open-webui-data`) so browsing old threads never wakes suspended sandboxes. Connects to `http://session-router:8090/v1` with `ENABLE_FORWARD_USER_INFO_HEADERS=True`.
2. **Headless Session Router (`session-router/server.py`):** Maps `GET /v1/models` to `kubectl ate get actor-templates` (15 s cache), binds each `(X-OpenWebUI-Chat-Id, ActorTemplate)` pair to `agent-<sha256[:8]>`, provisions actors and egress policies on first turn, forwards requests to `atenet-router` over SPIFFE mTLS, streams SSE tool progress as Markdown, and runs `IdleSuspender` every `5 s` to suspend actors inactive beyond `60 s`.
3. **Agent Substrate + Unmodified Harnesses:** Runs stock Hermes Agent or OpenCode inside per-session gVisor sandboxes (`SNAPSHOT_FIDELITY_MEMORY` checkpoint/restore) with `atenet-egress` policy enforcement.
4. **`llm-d-router` + `vLLM`:** Serves open-weight models with prefix-cache-aware routing and traffic objectives (`x-llm-d-inference-objective`).

For cross-plane optimization *during* active multi-turn sessions (mid-LLM sandbox suspension and mid-tool KV cache offload/prewarm), see the companion Part 2 demo `demos/cross-plane-always-on-agent/`.

## Cleanup

Remove the Open WebUI and `session-router` workloads from your cluster namespace:

```bash
make -C demos/always-on-sandboxed-agent teardown
```
