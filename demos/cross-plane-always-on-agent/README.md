# Cross-Plane Always-On Agent Optimization

> **Status:** Experimental | **Capabilities:** `predicted-latency-routing`, `precise-prefix-cache-routing`, `tiered-prefix-cache`, `session-aware-routing`, `agentic-api`, `pod-snapshot` | **Modes:** Local Simulator + Live Cluster (Reference Environment)

Builds directly on the Part 1 cloud-hosted always-on agent foundation (`demos/always-on-sandboxed-agent/`) to coordinate compute and memory across both **Agent Substrate** and **`llm-d`** *during* active multi-turn coding sessions. Combining mid-LLM sandbox suspension (**Plane A**) with mid-tool KV cache offload and proactive prewarm (**Plane B**) serves **2x-3x more concurrent coding sessions on fixed hardware** (`8/8` vs. `4/8` baseline at `2x` load; `12/12` vs. `7/12` baseline at `3x` load) with zero duplicate LLM calls and lower live TTFT.

![Cross-Plane Always-On Agent Architecture](docs/images/architecture_overview.png)

## Overview

- **Part 1 Foundation:** Starts from the unmodified-harness architecture in `demos/always-on-sandboxed-agent/` (LibreChat (MIT), Agent Substrate gVisor sandboxes, unmodified Hermes Agent / OpenCode harnesses, `llm-d-router` + `vLLM`, and headless `session-router`).
- **What Part 2 adds:**
  - **Plane A (Mid-LLM Actor Suspend & Idempotent Replay):** While the LLM generates tokens for 6 to 30 seconds, `xplane` detaches the upstream `vLLM` call, suspends the waiting gVisor sandbox (`0 vCPU / 0 GiB`) via `SuspendActor`, and stores the completed payload keyed by `X-Agent-Call-Id`. Inside the sandbox, a thin transport hook (`actor-shim/cpo_retry_hook.py`) transparently catches the `tunnel.Deactivate()` disconnect or `503 X-CPO-Suspended: true` and replays against `xplane` with zero duplicate LLM calls.
  - **Plane B (Mid-Tool KV Cache Offload & Prewarm):** While the sandbox runs long shell or test commands, `router-plugin/` predicts tool latency (`ResponseComplete`) and coordinates KV cache archive and proactive prewarm with `llm-d-router` and `vLLM` `OffloadingConnector`.
  - **Live Fixed-Capacity Benchmark & Offline Ablation (`bench/`):** Full 12-cell live GKE fixed-capacity sweep (`bench/run_live_gke_capacity_bench.py`, `bench/results/live_gke_capacity_results.json`) plus deterministic 100-session TraceLab `v0.0.2` 5-arm ablation (`bench/run_tracelab_ablation.py`, `bench/results/ablation_results.json`).
- **Deep dives:**
  - Engineering write-up: [docs/blog_post_2_cross_plane.md](docs/blog_post_2_cross_plane.md)
  - Full technical report & telemetry: [docs/tech_report.md](docs/tech_report.md)
- **Upstream guides:**
  - [Predicted Latency Routing](https://github.com/llm-d/llm-d/tree/main/guides/predicted-latency-routing)
  - [Precise Prefix Cache Routing](https://github.com/llm-d/llm-d/tree/main/guides/precise-prefix-cache-routing)
  - [Tiered Prefix Cache](https://github.com/llm-d/llm-d/tree/main/guides/tiered-prefix-cache)

## Quickstart (Simulator)

Run the TraceLab-calibrated `router-predictor-proxy` locally in simulated mock-backend mode with Go 1.22+ and no Kubernetes cluster or GPUs required:

```bash
# From the repository root:
make sim DEMO=cross-plane-always-on-agent

# Or directly from this directory:
make -C demos/cross-plane-always-on-agent simulate
# Status & endpoints: http://localhost:8086/
```

Explore the cross-plane advisory headers and SessionControlAPI endpoints locally:

1. Inspect simulator status and fitted predictor tables:
   ```bash
   curl -s http://localhost:8086/ | python3 -m json.tool
   curl -s http://localhost:8086/v1/predictor/stats | python3 -m json.tool
   ```
2. Query the Plane A `PreRequest` LLM wait predictor (`X-CPO-Suspend-Recommended`):
   ```bash
   curl -i -X POST http://localhost:8086/v1/predict/llm \
     -H 'Content-Type: application/json' \
     -d '{"input_tokens":60000,"prefix_tokens":58000,"append_tokens":2000,"est_output_tokens":350,"queue_depth":1}'
   ```
3. Query the Plane B `ResponseComplete` tool-wait predictor (`X-KV-Offload-Recommended`, `X-KV-Prewarm-Delay-Ms`):
   ```bash
   curl -i -X POST http://localhost:8086/v1/predict/tool \
     -H 'Content-Type: application/json' \
     -d '{"tool_names":["Read","Bash"]}'
   ```
4. Exercise the simulated SessionControlAPI archive and prefetch lifecycle:
   ```bash
   curl -s -X POST http://localhost:8086/v1alpha/sessions/sess-demo/archive \
     -H 'Content-Type: application/json' -d '{"atespace":"local-demo","target_tier":"DRAM"}'
   curl -s -X POST http://localhost:8086/v1alpha/sessions/sess-demo/prefetch \
     -H 'Content-Type: application/json' -d '{"atespace":"local-demo","sourceTier":"L2_DRAM"}'
   ```
5. To run the full local 3-process cross-plane loop (`router-predictor-proxy` + `actor-shim/mock_actor.py` + `xplane`), build `github.com/liu-cong/xplane` and launch with `XPLANE_BIN=/path/to/xplane make -C demos/cross-plane-always-on-agent simulate`.

## Live Cluster Deployment & Reference Environment

The live manifests in `deploy/` and benchmark runner in `bench/` target a Kubernetes cluster with Agent Substrate and `llm-d` + `vLLM`.

| Field | Reference Environment |
| :--- | :--- |
| Platform | GKE 1.32+ with Agent Substrate (`ateworker-gvisor` fixed 4-slot pool: `2` workers x `4 vCPU / 8,448 MiB`, `2 vCPU / 4 GiB` per actor) + `xplane` CPO |
| Accelerators | `8x NVIDIA A100-SXM4-40GB` GPUs (`2x TP=4` decode replicas) |
| Serving Engine | `vLLM v0.31.0` (`OffloadingConnector`, `128 GiB` Host-DRAM KV offload per pod) behind `llm-d` EPP |
| Model | `Qwen/Qwen3-32B` |

### Key Live Benchmark Results (Fixed 4-Slot Actor Pool)

![Live GKE Fixed-Capacity Benchmark: Concurrent Sessions Served and Throughput](docs/images/live_gke_capacity_sweep.png)

- **Concurrency capacity:** `100%` of sessions served at `2x` (`8/8` vs. `4/8` baseline) and `3x` (`12/12` vs. `7/12` baseline) worker-pool oversubscription while keeping `peak_running_actors <= 4`.
- **Throughput & latency:** `+51.1%` turns/min at `N=8` (`33.34` vs. `22.07`), `+22.3%` output tok/s at `N=12` (`98.04` vs. `80.15` Plane A; `88.69` Combined), `+2.9` to `+8.1` pp live `vLLM` prefix-cache hit rate (`87.0%` vs. `79.0%` at `N=12`), and `-5.3%` to `-11.3%` live `vLLM` TTFT p50 (`172.9-182.5 ms` vs. `191.7-196.0 ms`) with zero duplicate LLM calls.

### Deploy & Reproduce

```bash
# Preview all rendered Kubernetes manifests offline
./deploy/deploy.sh --dry-run

# Deploy router-predictor-proxy, xplane CPO, session-router, MongoDB, and LibreChat (MIT)
export IMAGE_REPO="your-registry.example.com/your-project/llmd-demos"
export NAMESPACE="llm-d-agent-substrate"
make -C demos/cross-plane-always-on-agent deploy

# Optional: reproduce the live fixed-capacity sweep (inside cluster bench-driver)
make -C demos/cross-plane-always-on-agent benchmark

# Optional: reproduce the offline 100-session TraceLab v0.0.2 ablation
DATASET_PATH=/path/to/replay_sessions.jsonl python3 bench/run_tracelab_ablation.py
python3 bench/generate_charts.py
```

Import `deploy/observability/grafana-cross-plane-dashboard.json` into Grafana for combined Plane A and Plane B observability.

## Architecture

1. **Part 1 Interactive Front Door (`demos/always-on-sandboxed-agent/`):** LibreChat (MIT, `librechat` + `mongodb` + `librechat-config` forwarding `X-Session-Id: {{LIBRECHAT_BODY_CONVERSATIONID}}`) + headless `session-router` + Agent Substrate SPIFFE mTLS ingress and `IdleSuspender`.
2. **Router Predictor Proxy (`router-plugin/`):** Standalone Go proxy implementing `llm-d-router`-shaped `PreRequest` (`E[T_llm]`) and `ResponseComplete` (`E[T_tool]`) hooks plus `vLLM` KV offload gating and proactive `max_tokens=1` prewarm. (POC-only empirical TraceLab lookup table; production online prediction is follow-up work.)
3. **Shared Cross-Plane Orchestrator (`xplane`, `deploy/02-cpo.yaml`):** Runs Topology 1 (`--in-actor-replay=true`) with a bounded single-flight replay store keyed by `X-Agent-Call-Id`, coordinating Plane A `SuspendActor`/`ResumeActor` and Plane B `SessionControlAPI` archive/prefetch.
4. **In-Actor Retry Hook (`actor-shim/cpo_retry_hook.py`):** Thin `httpx`/`aiohttp` transport wrapper inside unmodified coding harnesses that stamps deterministic `X-Agent-Call-Id` headers and replays transparently after mid-LLM suspend disconnects or `503 X-CPO-Suspended: true`.

![Single-Actor Mid-LLM Suspension, Replay, and Mid-Tool KV Offload Sequence](docs/images/mid_llm_suspend_sequence.png)

## Cleanup

Delete the deployed cross-plane workloads and dataset ConfigMap from your namespace:

```bash
make -C demos/cross-plane-always-on-agent teardown
```
