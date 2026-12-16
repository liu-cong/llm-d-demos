# Cross-Plane Always-On Agent Optimization

> **Status:** Experimental | **Capabilities:** `predicted-latency-routing`, `precise-prefix-cache-routing`, `tiered-prefix-cache`, `session-aware-routing`, `agentic-api`, `pod-snapshot` | **Modes:** Live Cluster (Reference Environment)

Delta overlay on [`demos/always-on-sandboxed-agent/`](../always-on-sandboxed-agent/README.md) (Part 1) that coordinates compute and memory across **Agent Substrate** and **`llm-d`** *during* active multi-turn coding sessions. Combining mid-LLM sandbox suspension (**Plane A**) with mid-tool KV cache offload and proactive prewarm (**Plane B**) serves **2x-3x more concurrent coding sessions on fixed hardware** (`8/8` vs. `4/8` baseline at `2x` load; `12/12` vs. `7/12` baseline at `3x` load) with zero duplicate LLM calls and lower live TTFT.

![Cross-Plane Always-On Agent Architecture](docs/images/architecture_overview.png)

## Delta Layout & Part 1 Reuse

This directory intentionally keeps **only** the Part 2 cross-plane additions and reuses `../always-on-sandboxed-agent/` for frontends, transcript storage, and base session routing:

| Layer | Location | What It Provides |
| :--- | :--- | :--- |
| **Part 1 Base (Reused)** | `../always-on-sandboxed-agent/` | LibreChat (MIT) + MongoDB PVC (or optional `kagent` / Google ADK Web frontends), headless `session-router`, and base Agent Substrate setup. |
| **Plane B Predictor Proxy (New)** | `router-plugin/`, `deploy/01-router-predictor.yaml` | Standalone Go proxy implementing `llm-d-router`-shaped `PreRequest` (`E[T_llm]`) and `ResponseComplete` (`E[T_tool]`) hooks plus `vLLM` KV offload gating and proactive `max_tokens=1` prewarm. (POC-only empirical TraceLab lookup table; production online prediction is follow-up work.) |
| **Shared `xplane` CPO (New)** | `deploy/02-cpo.yaml` | Runs `xplane` in Topology 1 mode (`--infer-mode=direct-sync --in-actor-replay=true`) with a bounded single-flight replay store keyed by `X-Agent-Call-Id`, coordinating Plane A `SuspendActor`/`ResumeActor` and Plane B `SessionControlAPI` archive/prefetch. |
| **In-Actor Retry Hook (New)** | `actor-shim/cpo_retry_hook.py` | Thin `httpx`/`aiohttp` transport wrapper inside unmodified coding harnesses that stamps `X-Agent-Call-Id` and replays transparently after mid-LLM suspend disconnects or `503 X-CPO-Suspended: true`. |
| **Observability & Benchmarks (New)** | `deploy/observability/grafana-cross-plane-dashboard.json`, `bench/` | Combined Plane A + Plane B Grafana dashboard, 12-cell live GKE fixed-capacity sweep (`bench/run_live_gke_capacity_bench.py`), and deterministic 100-session TraceLab `v0.0.2` 5-arm ablation (`bench/run_tracelab_ablation.py`). |

- **Deep dive:** [docs/tech_report.md](docs/tech_report.md)
- **Upstream guides:**
  - [Agent Substrate Guide](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate) ([modelserver](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver), [router](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router))
  - [Predicted Latency Routing](https://github.com/llm-d/llm-d/tree/main/guides/predicted-latency-routing)
  - [Precise Prefix Cache Routing](https://github.com/llm-d/llm-d/tree/main/guides/precise-prefix-cache-routing)
  - [Tiered Prefix Cache](https://github.com/llm-d/llm-d/tree/main/guides/tiered-prefix-cache)

## Live Cluster Deployment & Reference Environment

The manifests in `deploy/` layer `router-predictor-proxy` and `xplane` CPO onto a Kubernetes cluster running Part 1 (`../always-on-sandboxed-agent/`), Agent Substrate, and the upstream `llm-d` `agent-substrate` inference stack (referenced directly below without duplicating modelserver or router YAMLs).

- **Recommended upstream deployment recipe:** Deploy [`guides/agent-substrate/modelserver`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver) (`Qwen/Qwen3-32B`, `2x TP=2` H100/A100-80GB GPU default with `OffloadingConnector` Host-DRAM offload and `--max-model-len=65536`; optional TPU v7x GKE overlay) and [`guides/agent-substrate/router`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router) (`agent-substrate.values.yaml`, exposing `http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80/v1`).
- **Saved benchmark hardware provenance (recorded JSONs in `bench/results/`):** The 12-cell live GKE capacity sweep (`bench/results/live_gke_capacity_results.json`) was recorded on a fixed 4-slot `ateworker-gvisor` pool backed by `8x NVIDIA A100-SXM4-40GB` GPUs (`2x TP=4` replicas) running `vLLM v0.31.0` (`OffloadingConnector`, `128 GiB` Host-DRAM KV offload per pod) and `Qwen/Qwen3-32B`:

| Field | Saved Benchmark Hardware Provenance (`bench/results/live_gke_capacity_results.json`) |
| :--- | :--- |
| Platform | GKE 1.32+ with Agent Substrate (`ateworker-gvisor` fixed 4-slot pool: `2` workers x `4 vCPU / 8,448 MiB`, `2 vCPU / 4 GiB` per actor) + `xplane` CPO |
| Accelerators | `8x NVIDIA A100-SXM4-40GB` GPUs (`2x TP=4` decode replicas) |
| Serving Engine | `vLLM v0.31.0` (`OffloadingConnector`, `128 GiB` Host-DRAM KV offload per pod) behind `llm-d` EPP |
| Model | `Qwen/Qwen3-32B` |

### Key Live Benchmark Results (Fixed 4-Slot Actor Pool)

![Live GKE Fixed-Capacity Benchmark: Concurrent Sessions Served and Throughput](docs/images/live_gke_capacity_sweep.png)

- **Concurrency capacity:** `100%` of sessions served at `2x` (`8/8` vs. `4/8` baseline) and `3x` (`12/12` vs. `7/12` baseline) worker-pool oversubscription while keeping `peak_running_actors <= 4`.
- **Throughput & latency:** `+51.1%` turns/min at `N=8` (`33.34` vs. `22.07`), `+22.3%` output tok/s at `N=12` (`98.04` vs. `80.15` Plane A; `88.69` Combined), `+2.9` to `+8.1` pp live `vLLM` prefix-cache hit rate (`87.0%` vs. `79.0%` at `N=12`), and `-5.3%` to `-11.3%` live `vLLM` TTFT p50 (`172.9-182.5 ms` vs. `191.7-196.0 ms`) with zero duplicate LLM calls.

### Prerequisites

1. **Upstream `llm-d` Model Server & Router Stack:** Deploy [`guides/agent-substrate/modelserver`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver) (`Qwen/Qwen3-32B`, `2x TP=2` H100/A100-80GB default with `OffloadingConnector` Host-DRAM offload; optional TPU v7x GKE overlay) and [`guides/agent-substrate/router`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router) (`agent-substrate.values.yaml`, exposing `http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80/v1`, matching the default `UPSTREAM_LLMD_URL=http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80`).
   - **Plane A (mid-LLM actor suspend and replay)** works out of the box with upstream `guides/agent-substrate/router`.
   - **Plane B KV hints (`SESSION_CONTROL_URL` `:9002`)** require the experimental `SessionControlAPI` endpoint (`/v1alpha/sessions/{id}/{archive,prefetch}`, see [docs/tech_report.md](docs/tech_report.md#ref-13)).
2. **Part 1 Base Demo:** Check out `demos/always-on-sandboxed-agent/` alongside this directory (or pass `--base-dir <path>` / `BASE_DIR=<path>`). If Part 1 is already deployed in `${NAMESPACE}`, pass `--overlay-only` (or run `make deploy-overlay`).
3. **TraceLab Dataset ConfigMap:** Provide `TRACELAB_DATASET_FILE=/path/to/replay_sessions.jsonl` (compressed automatically into ConfigMap `tracelab-replay-dataset` under 700 KB) or pre-create `tracelab-replay-dataset` in `${NAMESPACE}`.
4. **Agent Substrate Access:** Grant ServiceAccount `cpo` `editor` permissions on `${INTERACTIVE_ATESPACE}` and label `${NAMESPACE}` with `ate.dev/api-access=true`.
5. **Images:** Build and push `router-predictor-proxy` (`router-plugin/Dockerfile`) and `xplane` to `${IMAGE_REPO}`.

### Deploy & Reproduce

```bash
# Preview Part 2 cross-plane manifests standalone (works without Part 1 checked out)
./deploy/deploy.sh --dry-run

# Preview full stacked Part 1 + Part 2 manifests (when ../always-on-sandboxed-agent is present)
./deploy/deploy.sh --base-dir ../always-on-sandboxed-agent --with-base --dry-run

# Deploy Part 1 base (default FRONTEND=librechat; also supports kagent|adk-web) + Part 2 overlay
export IMAGE_REPO="your-registry.example.com/your-project/llmd-demos"
export NAMESPACE="llm-d-agent-substrate"
export TRACELAB_DATASET_FILE="/path/to/replay_sessions.jsonl"
make -C demos/cross-plane-always-on-agent deploy

# Or layer ONLY Part 2 onto an already-running Part 1 namespace
make -C demos/cross-plane-always-on-agent deploy-overlay

# Optional: reproduce the live fixed-capacity sweep (inside cluster bench-driver)
make -C demos/cross-plane-always-on-agent benchmark

# Optional: reproduce the offline 100-session TraceLab v0.0.2 ablation
DATASET_PATH=/path/to/replay_sessions.jsonl python3 bench/run_tracelab_ablation.py
python3 bench/generate_charts.py
```

Import `deploy/observability/grafana-cross-plane-dashboard.json` into Grafana for combined Plane A and Plane B observability.

## Architecture

1. **Part 1 Interactive Front Door (`../always-on-sandboxed-agent/`):** LibreChat (MIT), MongoDB (`mongodb-data` PVC), headless `session-router` (plus optional `kagent` / ADK Web frontends), Agent Substrate SPIFFE mTLS ingress, and `IdleSuspender`.
2. **Router Predictor Proxy (`router-plugin/`):** Standalone Go proxy implementing `llm-d-router`-shaped `PreRequest` (`E[T_llm]`) and `ResponseComplete` (`E[T_tool]`) hooks plus `vLLM` KV offload gating and proactive `max_tokens=1` prewarm.
3. **Shared Cross-Plane Orchestrator (`xplane`, `deploy/02-cpo.yaml`):** Topology 1 replay orchestrator coordinating Plane A `SuspendActor`/`ResumeActor` and Plane B `SessionControlAPI` archive/prefetch.
4. **In-Actor Retry Hook (`actor-shim/cpo_retry_hook.py`):** Thin `httpx`/`aiohttp` transport wrapper inside unmodified coding harnesses that stamps deterministic `X-Agent-Call-Id` headers and replays transparently after mid-LLM suspend disconnects or `503 X-CPO-Suspended: true`.

![Single-Actor Mid-LLM Suspension, Replay, and Mid-Tool KV Offload Sequence](docs/images/mid_llm_suspend_sequence.png)

## Cleanup

Remove the Part 2 cross-plane workloads (`router-predictor-proxy`, `cpo`, and `tracelab-replay-dataset`) from your namespace:

```bash
make -C demos/cross-plane-always-on-agent teardown

# To also tear down Part 1 base workloads:
./deploy/deploy.sh --base-dir ../always-on-sandboxed-agent --with-base --teardown
```
