<!-- SPDX-License-Identifier: Apache-2.0 -->
# AX (Agent Executor) Path Setup

Runs `session-router` against [AX (`google/ax`)](https://github.com/google/ax) (`CONTROLLER=ax`) instead of calling `kubectl ate` directly for each chat sandbox's lifecycle. Tested with AX `v0.4.0` on Agent Substrate `v1.0.1`.

This guide covers **only AX-specific setup**. It assumes you have already deployed the upstream prerequisites from the [demo README](../../README.md) and [Shared Upstream Prerequisites](../../../../shared/docs/upstream-prerequisites.md):

- A GKE cluster running Agent Substrate `v1.0.1` (`ate-api`, `atenet-router`, `atelet`, and a gVisor worker node pool labeled `pool=hermes` with taint `ate.dev/sandboxClass=hermes:NoSchedule`).
- The upstream `llm-d` `agent-substrate` inference stack (`Qwen/Qwen3-32B` model server and `agent-substrate-epp` router) in `${NAMESPACE}` (`llm-d-agent-substrate` by default).

## How AX Mode Works

- **Lifecycle (`CONTROLLER=ax`)**: On turn 1 of a chat, `session-router` runs `ax apply -f -` with an `ax.io/v1alpha1` `Task` referencing `spec.profile.ateTemplate` (`hermes-ax`) and `spec.gateway` (`llmd-egress`), then runs `ax resume task` so `ax-runner` receives the Task and starts Hermes. On idle timeout it runs `ax suspend task`. Subsequent turns wake the sandbox transparently through `atenet-router`.
- **Port split (`ACTOR_PORT=8080`)**: `ax-runner` owns port `80` inside the sandbox (`/readyz` wakeup probe and Task push). Hermes runs on port `8080` as UID/GID `1000` with `HOME=/workspace` and `HERMES_HOME=/workspace/.hermes`, because `ax-runner` drops privileges to `1000:1000` and chowns `/workspace`, not `/data`.
- **Routing (`ROUTER_CONNECT_URL`)**: Because `ACTOR_PORT != 80`, `session-router` forwards `POST /v1/chat/completions` through the mTLS HTTP `CONNECT` listener of `atenet-router` on port `8444`, with `CONNECT <actor>:8080 HTTP/1.1` and header `ate-target-actor: <atespace>/<actor>`.
- **Turn 1 retries**: Hermes starts after `ax resume task` returns, so `atenet-router` answers `502`, `503`, or `504` for a few seconds. In AX mode the router retries these for about 30 s (`WAKE_RETRY_ATTEMPTS=16`, `WAKE_RETRY_DELAY_SECONDS=2`).

Run every command below from `demos/always-on-sandboxed-agent` in one shell with `kubectl` pointed at your cluster. The local `ax` CLI reaches `ax-server` through your current kube context, so omit `--server` locally (the cluster DNS name of `ax-server` resolves only inside the cluster).

## Variables

```bash
export NAMESPACE="${NAMESPACE:-llm-d-agent-substrate}"
export GUIDE_NAME="${GUIDE_NAME:-agent-substrate}"
export INTERACTIVE_ATESPACE="${INTERACTIVE_ATESPACE:-agent-hermes-interactive}"
export LLMD_HOST="agent-substrate-epp.${NAMESPACE}.svc.cluster.local"
export LLMD_BASE_URL="http://${LLMD_HOST}:80/v1"
export MODEL_NAME="${MODEL_NAME:-Qwen/Qwen3-32B}"
export IMAGE_REGISTRY="<your registry>"         # e.g. us-central1-docker.pkg.dev/<project>/<repo>
export AX_SERVER_URL="ax-server.ax-system.svc.cluster.local:8080"
export ATENET_ADDR="atenet-router.ate-system.svc:443"
export HERMES_WORKER_REPLICAS="${HERMES_WORKER_REPLICAS:-4}"
export SUBSTRATE_WORKER_IMAGE="${SUBSTRATE_WORKER_IMAGE:-ghcr.io/agent-substrate/substrate/ateworker-gvisor:v1.0.1}"
export LLMD_SRC="${LLMD_SRC:-$HOME/llm-d}"      # upstream llm-d checkout (for the Hermes actor image)
```

## AX Prerequisites

1. Tools: `kubectl`, `envsubst` (`gettext`), `docker`, `openssl`, `curl`, `jq`, and `kubectl-ate` `v1.0.1`.
2. **Install AX `v0.4.0`** (CLI + cluster control plane in namespace `ax-system`, requires cluster admin):

   ```bash
   curl -fsSL https://github.com/google/ax/releases/download/v0.4.0/install.sh | AX_VERSION=v0.4.0 sh
   export PATH="$HOME/.ax/bin:$PATH"              # install.sh installs ax into ~/.ax/bin
   ax version                                      # ax version v0.4.0 (API v1alpha1)
   ax install                                      # ends with: ==> AX is ready in namespace "ax-system".
   ```

3. **SPIFFE allowlist on `atenet-router`**: `atenet-router` must allow both `ax-server` (pushes each Task to `ax-runner`) and `session-router` (forwards chat turns). Remember that `ate-setup --ingress-allowed-spiffe-ids` replaces the entire allowlist, so pass both SPIFFE IDs together:

   ```bash
   --ingress-allowed-spiffe-ids "spiffe://cluster.local/ns/ax-system/sa/ax-server,spiffe://cluster.local/ns/${NAMESPACE}/sa/session-router"
   ```

   Verify:

   ```bash
   kubectl -n ate-system get pods -o yaml | grep -o -- '--ingress-allowed-spiffe-ids=[^" ]*' | sort -u
   ```

## AX Container Images

1. **`AX_RUNNER_VOLUME_IMAGE`**: Digest-pinned `ax-runner` volume image from the AX `v0.4.0` release, mounted at `/opt/ax` in the `ActorTemplate`:

   ```bash
   curl -fsSL https://github.com/google/ax/releases/download/v0.4.0/images.env -o /tmp/ax-images.env
   . /tmp/ax-images.env && export AX_RUNNER_VOLUME_IMAGE="${AX_RUNNER_VOLUME_REF}"
   ```

2. **`HERMES_IMAGE`**: Built from the upstream `llm-d` `guides/agent-substrate/hermes/actor` directory. Because `ax-runner` drops privileges to UID `1000`, every file in the image must be world-readable (`chmod -R a+rX`), or Hermes exits with `PermissionError` on `/opt/hermes/config.yaml.tmpl`:

   ```bash
   [ -d "${LLMD_SRC}" ] || git clone https://github.com/llm-d/llm-d.git "${LLMD_SRC}"
   HERMES_SRC="$(mktemp -d)"
   cp -r "${LLMD_SRC}/guides/agent-substrate/hermes/actor/." "${HERMES_SRC}" && chmod -R a+rX "${HERMES_SRC}"
   docker build --platform linux/amd64 -t "${IMAGE_REGISTRY}/hermes:ax-hermes" "${HERMES_SRC}"
   docker push "${IMAGE_REGISTRY}/hermes:ax-hermes"
   export HERMES_IMAGE="$(docker inspect --format='{{range .RepoDigests}}{{println .}}{{end}}' "${IMAGE_REGISTRY}/hermes:ax-hermes" | grep -m1 "^${IMAGE_REGISTRY}/hermes@")"
   ```

3. **`SESSION_ROUTER_IMAGE`**: Session router image bundling the `ax` CLI from AX `v0.4.0` (checksum-verified):

   ```bash
   export SESSION_ROUTER_IMAGE="${IMAGE_REGISTRY}/session-router:ax"
   docker build --platform linux/amd64 --build-arg AX_VERSION=v0.4.0 -t "${SESSION_ROUTER_IMAGE}" session-router
   docker run --rm --entrypoint ax "${SESSION_ROUTER_IMAGE}" version    # ax version v0.4.0 (API v1alpha1)
   docker push "${SESSION_ROUTER_IMAGE}"
   ```

## Deploy AX Components

1. **Hermes API key Secret**: Ensure `hermes-api-key` exists in `${NAMESPACE}` (skip if already created in the base prerequisites):

   ```bash
   kubectl -n "${NAMESPACE}" get secret hermes-api-key >/dev/null 2>&1 \
     || kubectl -n "${NAMESPACE}" create secret generic hermes-api-key --from-literal=HERMES_API_KEY="$(openssl rand -hex 24)"
   export HERMES_API_KEY="$(kubectl -n "${NAMESPACE}" get secret hermes-api-key -o jsonpath='{.data.HERMES_API_KEY}' | base64 -d)"
   ```

2. **Atespace and WorkerPool** ([`hermes-workerpool.yaml.tmpl`](hermes-workerpool.yaml.tmpl)): Provisions workers with `2.5` CPU / `3 GiB` (upstream default: `1` CPU / `1536 Mi`) so a `hermes-ax` actor (`2` CPU / `2 GiB`) fits:

   ```bash
   kubectl ate create atespace "${INTERACTIVE_ATESPACE}" || true
   envsubst < deploy/ax/hermes-workerpool.yaml.tmpl | kubectl apply -f -
   kubectl ate get workers                         # wait until hermes-workerpool workers are WORKER_STATE_ACTIVE
   ```

3. **ActorTemplate** ([`hermes-ax-template.yaml.tmpl`](hermes-ax-template.yaml.tmpl)): Create this after the workers are active so Agent Substrate takes the golden snapshot cleanly. Edits to an existing template name are ignored; delete and recreate to update:

   ```bash
   envsubst < deploy/ax/hermes-ax-template.yaml.tmpl | kubectl ate create actor-template -f -
   kubectl ate get actor-templates -a "${INTERACTIVE_ATESPACE}"    # wait until GOLDEN TAG is set (~20 s)
   ```

4. **AX Gateway** ([`gateway.yaml.tmpl`](gateway.yaml.tmpl)): Declares HTTP egress on port `80` to `${LLMD_HOST}` (`agent-substrate-epp`). AX `v0.4.0` uses `apply` (builds after `google/ax#874` use `create`):

   ```bash
   envsubst < deploy/ax/gateway.yaml.tmpl | ax apply -f -          # gateway.ax.io/llmd-egress created
   ```

5. **AX Session Router** ([`session-router-ax.yaml`](session-router-ax.yaml)):

   ```bash
   envsubst < deploy/ax/session-router-ax.yaml | kubectl apply -f -
   kubectl -n "${NAMESPACE}" rollout status deployment/session-router
   ```

6. **Frontend UI (optional)**: Deploy any of the three symmetric frontends (`adk-web`, `kagent`, or `librechat`) with `SKIP_ROUTER=true` so `deploy.sh` leaves the AX `session-router` untouched. (If choosing `librechat`, ensure Secret `librechat-secrets` from the [demo README](../../README.md#prerequisites) exists first.)

   ```bash
   # Pick one frontend: adk-web | kagent | librechat
   SKIP_ROUTER=true ACTOR_TEMPLATE=hermes-ax MODEL_NAME="${MODEL_NAME}" ./deploy/deploy.sh --frontend <adk-web|kagent|librechat>
   ```

## Smoke Test: Two Turns Across an Idle Suspend

Turn 1 creates the Task and writes a file. After 60 s of inactivity, `IdleSuspender` runs `ax suspend task`. Turn 2 wakes the sandbox via `atenet-router` and runs the file, verifying `/workspace` and memory survive suspend:

```bash
kubectl -n "${NAMESPACE}" port-forward svc/session-router 8090:8090 >/dev/null & PF_PID=$!
sleep 2
curl -s http://127.0.0.1:8090/ | jq -r .controller
SESSION="smoke-$(date +%s)"
turn() {
  curl -sS http://127.0.0.1:8090/v1/chat/completions -H "Content-Type: application/json" -H "X-Session-Id: ${SESSION}" \
    -d "$(jq -n --arg c "$1" '{model: "hermes-ax", messages: [{role: "user", content: $c}]}')" | jq -r '.choices[0].message.content'
}
turn "Create /workspace/hello.py that prints 'Hello from Always-On Sandboxed Agent!', then read it back."
sleep 90
ax get tasks -a "${INTERACTIVE_ATESPACE}"
turn "Run python3 /workspace/hello.py and show me its output."
```

Expected output (wording varies per model run; turn 1 takes longer while the Task initializes):

```text
ax
<reply showing the contents of /workspace/hello.py>
<Task agent-<32 hex characters> in state Suspended>
<reply containing: Hello from Always-On Sandboxed Agent!>
```

## Cleanup (AX Components)

```bash
kill "${PF_PID}" 2>/dev/null || true
# If you deployed a frontend:
SKIP_ROUTER=true ./deploy/deploy.sh --frontend <adk-web|kagent|librechat> --teardown
# Delete active AX Tasks listed by: ax get tasks -a "${INTERACTIVE_ATESPACE}"
ax delete task <task-name> -a "${INTERACTIVE_ATESPACE}"
kubectl -n "${NAMESPACE}" delete deployment/session-router service/session-router serviceaccount/session-router --ignore-not-found=true
ax delete gateway llmd-egress -a "${INTERACTIVE_ATESPACE}"
kubectl ate delete actor-template hermes-ax -a "${INTERACTIVE_ATESPACE}"
kubectl -n "${INTERACTIVE_ATESPACE}" delete workerpool hermes-workerpool --ignore-not-found=true
```

## Security

`session-router` and `ax-server` `v0.4.0` have no built-in authentication. Any caller that reaches either service can create sandboxes and execute tools inside them. Keep both services cluster-internal (do not expose them via `LoadBalancer`, `Ingress`, or external `Gateway`), and restrict who can `port-forward` to them.

## Environment Variables (AX Mode)

| Variable | Default | Description |
| :--- | :--- | :--- |
| `CONTROLLER` | `substrate` | Set to `ax` to manage sandbox lifecycle with the `ax` CLI |
| `AX_SERVER_URL` | `""` | `ax-server` gRPC address passed via `--server` |
| `AX_GATEWAY_NAME` | `llmd-egress` | `ax.io/v1alpha1` `Gateway` bound to every created Task |
| `AX_BIN` | `ax` | Path or binary name for the `ax` CLI |
| `AX_APPLY_CMD` | `apply` | Task submit verb (`apply` for AX `v0.4.0`; `create` for builds after `google/ax#874`) |
| `AX_TASK_COMMANDS` | `""` | Optional JSON string array overriding `spec.commands` |
| `HERMES_TOOLSETS` | `terminal,file` | Comma-separated Hermes API server toolsets injected at startup |
| `ACTOR_PORT` | `80` | Target HTTP port inside the actor (`!= 80` enables `CONNECT` forwarding) |
| `ROUTER_CONNECT_URL` | derived `:8444` | `atenet-router` `CONNECT` proxy URL (e.g. `https://atenet-router.ate-system.svc:8444`) |
| `WAKE_RETRY_ATTEMPTS`, `WAKE_RETRY_DELAY_SECONDS` | `3`, `2` (AX manifest: `16`, `2`) | Retries on `503`/`504` (and `502` in AX mode) while a sandbox starts or wakes |
