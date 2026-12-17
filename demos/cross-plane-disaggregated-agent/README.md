# Cross-Plane Disaggregated Agent Optimization

> **Status:** Experimental | **Capabilities:** `predicted-latency-routing`, `precise-prefix-cache-routing`, `tiered-prefix-cache`, `session-aware-routing`, `agentic-api`, `pod-snapshot` | **Modes:** Live Cluster (Reference Environment)

Cross-plane optimization services (`infer-gateway/`, `tool-executor/`, `exec-actor/`, `pkg/tracelab/`), `xplane` `O1`-`O4` overlay, and live GKE fixed-capacity benchmark suite layered on top of **`demos/disaggregated-coding-agent/`** (Topology 2 Part 1, which stays zero-custom-Go). Using `xplane` in-band HTTP `202` headers and callbacks (`O1`-`O4`), it coordinates Agent Substrate gVisor sandboxes and `llm-d` (`vLLM` via `llm-d-router`) to triple concurrent session density (**4 -> 12 sessions** on a fixed 4-slot gVisor pool), multiply user throughput by **4.91x to 5.15x**, and slash actor wake wait by **93%** at 1x-2x load. `O4` verifies the cross-plane KV offload/prefetch control path (**12/24/37** prefetches across `N=4/8/12`, **0** errors); at `N<=12` on `8x A100`, GPU HBM does not evict (`kv_offload_cpu_to_gpu_bytes == 0`), so real DRAM-reload gains require KV pressure exceeding GPU HBM.

![Live GKE Topology 2 Fixed-Capacity Sweep](docs/images/live_gke_topo2_capacity_sweep.png)

![Live GKE Topology 2 Latency and Cross-Plane Telemetry](docs/images/live_gke_topo2_latency_and_planes.png)

## Overview

- **Clean separation from Part 1 (zero duplicated base stack):** Part 1 (`../disaggregated-coding-agent/`) contains only declarative frontends, `local-harness/` configs, namespace, and `topo2-gvisor-pool` (zero Go services). Part 2 owns all custom Go cross-plane optimization services (`exec-actor/`, `tool-executor/`, `infer-gateway/`, `pkg/tracelab/`), `xplane` `O1`-`O4` deployment manifests, `topo2-stateless-pool`, and `bench/`:
  - **`O1` (Mid-LLM Actor Suspend):** When `infer-gateway` returns `202 Accepted` with `X-LLM-Wait-Estimate-Ms >= 500`, `xplane` suspends the idle gVisor actor via `tool-executor` -> `ateapi-http-bridge`, freeing its slot immediately.
  - **`O2` (SSE Frame-1 Pre-Warm):** `infer-gateway` streams `llm-d` SSE chunks and fires `/v1/callbacks/frame1` on the first `delta.tool_calls` token so `xplane` overlaps stateful actor wake with the decode tail.
  - **`O3` (Stateless Tool Pod Pool, `topo2-stateless-pool`):** Routes stateless tools (`WebSearch`, `WebFetch`, `TodoWrite`, `AskUserQuestion`, `update_plan`) directly to lightweight Kubernetes pods (`exec-actor --mode=stateless`) with zero gVisor wake.
  - **`O4` (Mid-Tool KV Archive & Proactive Prefetch):** On `202 Accepted` with `X-Tool-Wait-Estimate-Ms >= 1500`, `xplane` drives `POST /v1alpha/sessions/{id}/archive` and proactive `max_tokens=1` `prefetch` calls through `infer-gateway` to `vLLM`.
- **Upstream guides:**
  - [Agent Substrate](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate) ([modelserver](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver), [router](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router))
  - [Predicted Latency Routing](https://github.com/llm-d/llm-d/tree/main/guides/predicted-latency-routing)
  - [Precise Prefix Cache Routing](https://github.com/llm-d/llm-d/tree/main/guides/precise-prefix-cache-routing)
  - [Tiered Prefix Cache](https://github.com/llm-d/llm-d/tree/main/guides/tiered-prefix-cache)

## Live Cluster Deployment & Reference Environment

| Field | Reference Environment |
| :--- | :--- |
| Platform | GKE 1.32+ with Agent Substrate (fixed 4-slot `ateworker-gvisor` pool), `llm-d-router`, and `xplane` |
| Accelerators | 8x NVIDIA A100-SXM4-40GB GPUs (`2x TP=4` replicas) |
| Serving Engine | `vLLM v0.31.0` (`OffloadingConnector`, Host-DRAM KV offload) |
| Model | `Qwen/Qwen3-32B` |

> **Upstream recipe vs. recorded benchmark hardware:** New deployments should reference the upstream [`guides/agent-substrate/modelserver`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver) (`Qwen/Qwen3-32B`, `2x TP=2` H100/A100-80GB default with `OffloadingConnector` Host-DRAM offload; optional TPU v7x GKE overlay) and [`guides/agent-substrate/router`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router) (`agent-substrate.values.yaml`, exposing `http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80/v1`, matching `deploy/deploy.sh`'s default `EPP_URL`) with zero duplicated YAMLs. The Reference Environment above records the `8x NVIDIA A100-SXM4-40GB` (`2x TP=4`, `vLLM v0.31.0`) hardware used to capture `bench/results/live_gke_topo2_results.json`.

### Prerequisites

1. Deploy the upstream `llm-d` `agent-substrate` [modelserver](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver) and [router](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router) recipes (`EPP_URL` defaults to `http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80` in `deploy/deploy.sh`), plus Agent Substrate (`ate-api`, `atenet-router`, gVisor node pool).
2. Deploy or have `demos/disaggregated-coding-agent/` available at `../disaggregated-coding-agent` (override with `BASE_DIR=/path/to/disaggregated-coding-agent`), or pass `--skip-base` to deploy Part 2 standalone into `NAMESPACE`.
3. Configure `CLUSTER_NAME`, `IMAGE_REGISTRY`, and `NAMESPACE` (defaults to `topo2-agent`, matching Part 1):
   ```bash
   export CLUSTER_NAME="your-gke-cluster"
   export IMAGE_REGISTRY="your-registry.example.com/your-project/llmd-demos"
   export NAMESPACE="topo2-agent"
   ```

### Deploy Overlay & Run Benchmark

```bash
# Preview Part 2 manifests offline (add --include-base when ../disaggregated-coding-agent exists)
./demos/cross-plane-disaggregated-agent/deploy/deploy.sh --dry-run

# Deploy Part 1 base stack + Part 2 Go services, O1-O4 overlay, topo2-stateless-pool & bench-driver
make -C demos/cross-plane-disaggregated-agent deploy

# Or deploy Part 2 standalone without running Part 1's deploy script (defaults to topo2-agent)
./demos/cross-plane-disaggregated-agent/deploy/deploy.sh --skip-base

# Run the live 12-cell fixed-capacity benchmark inside bench-driver
POD=$(kubectl -n "${NAMESPACE}" get pod -l app=bench-driver -o jsonpath='{.items[0].metadata.name}')
kubectl -n "${NAMESPACE}" cp demos/cross-plane-disaggregated-agent/bench/run_live_gke_topo2_bench.py \
  "${POD}:/tmp/run_live_gke_topo2_bench.py"
kubectl -n "${NAMESPACE}" exec "${POD}" -- \
  python3 /tmp/run_live_gke_topo2_bench.py \
  --vllm-ips "<vllm-pod-ip-1>,<vllm-pod-ip-2>" \
  --output /tmp/live_gke_topo2_results.json
```

> **Note:** Set `KUBECTL_ATE_BIN` in the `bench-driver` environment (default `/tmp/kubectl-ate`) if `kubectl-ate` is installed at a different path inside the pod.

### Measured 12-Cell Fixed-Capacity Results (`bench/results/live_gke_topo2_results.json`)

Evaluated on a fixed 4-slot `topo2-gvisor-pool` (`peak_running_actors == 4` and `control_errors_fail_open == 0` in all 12 cells):

| N | Arm | Sessions | Turns | Throughput (turns/min) | Turn p50 (ms) | Wake p50 (ms) | vLLM TTFT p50 (ms) | Prefix Hit (%) | Suspends | Frame-1 / O3 Skips | O4 Prefetches |
| ---: | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 4 | `baseline` | 4/4 | 12/12 | 19.90 | 10,875.2 | 6.19 | 200.00 | 73.5% | 0 | 0 / 0 | 0 |
| 4 | `o1_suspend` | 4/4 | 12/12 | 21.73 | 10,658.1 | 96.15 | 195.45 | 73.5% | 16 | 0 / 0 | 0 |
| 4 | `o1_o2_o3_frame1_stateless` | 4/4 | 12/12 | 19.39 | **9,042.9** | 6.63 | 200.00 | 73.5% | 16 | 12 / 4 | 0 |
| 4 | `full_cross_plane` | 4/4 | 12/12 | **23.02** | 9,956.2 | **6.46** | **188.64** | **84.6%** | 16 | 12 / 4 | 12 |
| 8 | `baseline` | 4/8 | 12/24 | 7.41 | 10,830.4 | 7.72 | 225.00 | 59.1% | 0 | 0 / 0 | 0 |
| 8 | `o1_suspend` | **8/8** | **24/24** | 28.83 | 11,810.0 | 110.16 | 220.00 | 73.5% | 32 | 0 / 0 | 0 |
| 8 | `o1_o2_o3_frame1_stateless` | **8/8** | **24/24** | 26.90 | 12,759.8 | **7.69** | 200.00 | 73.5% | 32 | 23 / 8 | 0 |
| 8 | `full_cross_plane` | **8/8** | **24/24** | **28.84** | 13,119.5 | 54.16 | **192.86** | **84.6%** | 32 | 22 / 8 | 24 |
| 12 | `baseline` | 4/12 | 12/36 | 6.73 | 15,305.1 | 6.19 | 250.00 | 49.4% | 0 | 0 / 0 | 0 |
| 12 | `o1_suspend` | **12/12** | **36/36** | **34.66** | **13,924.2** | 107.44 | 202.86 | 73.5% | 48 | 0 / 0 | 0 |
| 12 | `o1_o2_o3_frame1_stateless` | **12/12** | **36/36** | 32.52 | 14,666.2 | 167.71 | 202.86 | 73.6% | 48 | 33 / 12 | 0 |
| 12 | `full_cross_plane` | **12/12** | **36/36** | 33.04 | 15,808.6 | 140.93 | **200.40** | **85.0%** | 48 | 36 / 12 | 37 |

> **Note:** In `full_cross_plane`, `O4` executes `12/24/37` KV offload/prefetch round-trips with `0` control errors; at `N<=12` on `8x A100` (`40 GB` HBM per GPU), HBM does not evict (`kv_offload_cpu_to_gpu_bytes == 0`), so real DRAM-reload gains require KV pressure exceeding GPU HBM.

## Architecture

- `exec-actor/`: Go HTTP tool server (`--mode=actor` inside gVisor sandboxes and `--mode=stateless` for `O3`).
- `tool-executor/`: Asynchronous Go service dispatching stateful tool calls over SPIFFE mTLS via `atenet-router`, `O3` stateless bypass via `topo2-stateless-pool`, and returning `202 Accepted` + TraceLab wait estimates.
- `infer-gateway/`: Go inference adapter supporting OpenAI `/v1/chat/completions`, async `/v1/inference/background`, SSE Frame-1 callbacks (`O2`), and proactive KV prefetch (`O4`) directly against `llm-d-router` (`EPP_URL`).
- `pkg/tracelab/`: Empirical TraceLab session replay estimator (`replay_sessions.jsonl.gz`) shared by `infer-gateway`, `tool-executor`, and `exec-actor`.
- `deploy/00-stateless-pool-and-bench-driver.yaml`: Adds `topo2-stateless-pool` (`exec-actor --mode=stateless` for `O3`) and `bench-driver` (in-cluster SPIFFE mTLS benchmark driver).
- `deploy/01-xplane-o1-o4-overlay.yaml`: Deploys `infer-gateway` (`--kv-offload-enabled=true` + TraceLab dataset mount), `tool-executor` (`--stateless-pool-url`, `--ate-bridge-url`, TraceLab mount), `xplane` (`ServiceAccount`, `Deployment` with `ateapi-http-bridge` sidecar + `xplane` on `:8080` data / `:9090` admin / `:8089` bridge, and `Service`), and `ConfigMap/xplane-o1-o4-arms`.
- `deploy/deploy.sh`: Builds/pushes Part 2 Go images (unless `--skip-build`), optionally deploys Part 1 base (unless `--skip-base`), configures `atenet-router` SPIFFE allowlist, registers `atespace`/`access-policy`/`ActorTemplate`, and applies Part 2 manifests.
- `bench/run_live_gke_topo2_bench.py`: In-cluster 12-cell fixed-capacity concurrency sweep (recording results in `bench/results/live_gke_topo2_results.json`, including historical baseline verification telemetry).
- `bench/generate_charts.py` & `bench/results/`: Chart generator and measured JSON/PNG artifacts.

## Cleanup

```bash
# Remove Part 2 resources (add --teardown-base to also remove Part 1)
make -C demos/cross-plane-disaggregated-agent teardown
```
