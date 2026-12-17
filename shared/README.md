# Shared Assets & Utilities

This directory follows the **Rule of Two** from [DEMOS-POLICY.md](../DEMOS-POLICY.md):

- **Do not** build a shared demo runtime or frontend shell speculatively. Each demo under `demos/<slug>/` should stay self-contained and free to use whatever stack fits best.
- **Do** place official logos, reusable artwork, or small helper modules here once **two or more demos** actively depend on them.

## Contents

| Path | Purpose | Consumers |
| :--- | :--- | :--- |
| `assets/` | Official `llm-d` and ecosystem SVG marks. See [assets/README.md](assets/README.md). | All demos |
| `deploy/lib.sh` | Shell helpers (`normalize_image_registry`, `require_frontend`, `render_template`, `install_kagent_helm`, `uninstall_kagent_helm`, `sync_tracelab_configmap`). | Agent Substrate demos (`#4`-`#7`) |
| `frontends/librechat/base.yaml` | Parameterized MongoDB PVC/Deployment/Service + LibreChat Deployment/Service base manifest. | `always-on-sandboxed-agent`, `disaggregated-coding-agent` |
| `frontends/kagent/values-base.yaml` | Common `kagent` `v0.10.7` Helm values with bundled Postgres and stock cluster agents disabled. | `always-on-sandboxed-agent`, `disaggregated-coding-agent` |
| `go/tracelab/` | Pure-stdlib Go 1.23 module (`github.com/llm-d-incubation/llm-d-demos/shared/go/tracelab`) for TraceLab loading, train/test splitting, analytical LLM latency, tool classification, and wait estimation. | `cross-plane-always-on-agent`, `cross-plane-disaggregated-agent` |
| `docs/upstream-prerequisites.md` | Canonical links and checklist for upstream `llm-d/llm-d`, `agent-substrate/substrate`, `ai-on-gke/substrate-gke`, and `agent-substrate/env` prerequisites. | Agent Substrate demos (`#4`-`#7`) |
