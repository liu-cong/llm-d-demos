# Upstream Prerequisites for Agent Substrate Demos

Agent Substrate demos under `demos/` do not duplicate upstream model server, router, sandbox control-plane, or cluster provisioning manifests. Deploy the upstream components first using the canonical repositories below, then apply the demo overlays.

## 1. Inference Stack (`llm-d/llm-d`)

Deploy the `agent-substrate` model server and Endpoint Picker (`llm-d-router` / EPP) from [`llm-d/llm-d/guides/agent-substrate`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate):

- **Model server:** [`guides/agent-substrate/modelserver`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/modelserver) (`Qwen/Qwen3-32B`, `OffloadingConnector` Host-DRAM KV offload).
- **Router (`EPP`):** [`guides/agent-substrate/router`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/router) (`agent-substrate.values.yaml` enabling `agent-identity`, `session-affinity-scorer`, `prefix-cache-scorer`, and `flowControl`, exposing `agent-substrate-epp` on port `80`).
- **Egress & actor manifests:** [`guides/agent-substrate/manifests`](https://github.com/llm-d/llm-d/tree/main/guides/agent-substrate/manifests) (egress proxy and interactive actor templates).

## 2. Sandbox Runtime (`agent-substrate/substrate` & `ai-on-gke/substrate-gke`)

Install the Agent Substrate control plane (`ate-api`, `atenet-router`, `atelet`, and gVisor `runsc` worker pools):

- **Core substrate:** [`agent-substrate/substrate`](https://github.com/agent-substrate/substrate) (CRDs `WorkerPool`, `ActorTemplate`, `atespace`, `kubectl-ate` CLI, and actor lifecycle runtime).
- **GKE deployment & SPIFFE ingress:** [`ai-on-gke/substrate-gke`](https://github.com/ai-on-gke/substrate-gke) (cluster setup, gVisor node pools, and `ate-setup --ingress-allowed-spiffe-ids` to authorize demo service accounts against `atenet-router`).

## 3. Native MCP Sandbox Environment (`agent-substrate/env`)

Required by Topology 2 disaggregated demos (`demos/disaggregated-coding-agent/`, `demos/cross-plane-disaggregated-agent/`) that connect frontends or cross-plane services directly to `ate-env-api` Streamable HTTP MCP:

- **Environment service:** [`agent-substrate/env`](https://github.com/agent-substrate/env) (`ate-env-api` in namespace `ate-env` on port `7777`, `ate-env` CLI, and `ate-env manifest` / `ate-env create` quickstart).

## 4. Quick Checklist

1. `llm-d` model server + `agent-substrate-epp` healthy in `llm-d-agent-substrate`.
2. Agent Substrate (`ate-api`, `atenet-router`, `atelet`) running with SPIFFE allowlist configured for any demo callers.
3. For Topology 2 demos: `ate-env-api` deployed in `ate-env` and target environment created via `ate-env create`.
4. `IMAGE_REGISTRY` exported (or `IMAGE_REPO` alias) and `FRONTEND` explicitly selected (`adk-web`, `kagent`, or `librechat`) before running a demo's `deploy/deploy.sh`.
