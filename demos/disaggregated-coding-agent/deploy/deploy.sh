#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Idempotent Kubernetes deployment script for the Disaggregated Coding Agent
# (Topology 2: decoupled Brain & gVisor Hands).
#
# Supports:
#   --frontend librechat|adk-web|kagent   (default: librechat)
#   --dry-run                             Render manifests offline and verify vars
#   --teardown                            Delete deployed workloads
#   --skip-build                          Skip container image build/push
#   --skip-pubsub                         Skip GCP Pub/Sub & IAM provisioning
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEMO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

KUBE_CONTEXT="${KUBE_CONTEXT:-}"
PROJECT_ID="${PROJECT_ID:-your-gcp-project-id}"
CLUSTER_NAME="${CLUSTER_NAME:-your-gke-cluster}"
NAMESPACE="${NAMESPACE:-xplane-topo2}"
ADK_NAMESPACE="${ADK_NAMESPACE:-${NAMESPACE}}"
KAGENT_NAMESPACE="${KAGENT_NAMESPACE:-kagent}"
KAGENT_VERSION="${KAGENT_VERSION:-0.10.7}"
ATESPACE="${ATESPACE:-xplane-topo2}"
ACTOR_TEMPLATE="${ACTOR_TEMPLATE:-topo2-exec-actor}"
MODEL_NAME="${MODEL_NAME:-Qwen/Qwen3-32B}"
FRONTEND="${FRONTEND:-librechat}"

EPP_URL="${EPP_URL:-http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80}"
ATE_API_ENDPOINT="${ATE_API_ENDPOINT:-api.ate-system.svc:443}"
ATENET_ADDR="${ATENET_ADDR:-atenet-router.ate-system.svc:443}"

REQ_TOPIC="${REQ_TOPIC:-topo2-llm-requests}"
REQ_SUB="${REQ_SUB:-topo2-llm-requests-sub}"
RES_TOPIC="${RES_TOPIC:-topo2-llm-results}"
RES_SUB="${RES_SUB:-topo2-llm-results-sub}"
PUBSUB_SA_NAME="${PUBSUB_SA_NAME:-llm-d-topo2-pubsub}"
PUBSUB_GSA_EMAIL="${PUBSUB_GSA_EMAIL:-${PUBSUB_SA_NAME}@${PROJECT_ID}.iam.gserviceaccount.com}"

IMAGE_REGISTRY="${IMAGE_REGISTRY:-${IMAGE_REPO:-your-registry.example.com/your-project/llmd-demos}}"
IMAGE_TAG="${IMAGE_TAG:-latest}"
EXEC_ACTOR_IMAGE="${EXEC_ACTOR_IMAGE:-${IMAGE_REGISTRY}/topo2-exec-actor:${IMAGE_TAG}}"
TOOL_EXECUTOR_IMAGE="${TOOL_EXECUTOR_IMAGE:-${IMAGE_REGISTRY}/topo2-tool-executor:${IMAGE_TAG}}"
INFER_GATEWAY_IMAGE="${INFER_GATEWAY_IMAGE:-${IMAGE_REGISTRY}/topo2-infer-gateway:${IMAGE_TAG}}"
CHAT_GATEWAY_IMAGE="${CHAT_GATEWAY_IMAGE:-${IMAGE_REGISTRY}/topo2-chat-gateway:${IMAGE_TAG}}"
ADK_WEB_IMAGE="${ADK_WEB_IMAGE:-${IMAGE_REGISTRY}/topo2-adk-web:${IMAGE_TAG}}"
XPLANE_IMAGE="${XPLANE_IMAGE:-${IMAGE_REGISTRY}/xplane:${IMAGE_TAG}}"
ATEAPI_BRIDGE_IMAGE="${ATEAPI_BRIDGE_IMAGE:-${IMAGE_REGISTRY}/ateapi-http-bridge:${IMAGE_TAG}}"
ATEWORKER_GVISOR_IMAGE="${ATEWORKER_GVISOR_IMAGE:-ghcr.io/agent-substrate/substrate/ateworker-gvisor:v1.0.0}"

LIBRECHAT_IMAGE="${LIBRECHAT_IMAGE:-ghcr.io/danny-avila/librechat:latest}"
MONGODB_IMAGE="${MONGODB_IMAGE:-mongo:7}"
LIBRECHAT_DOMAIN_CLIENT="${LIBRECHAT_DOMAIN_CLIENT:-http://localhost:3080}"
LIBRECHAT_DOMAIN_SERVER="${LIBRECHAT_DOMAIN_SERVER:-http://localhost:3080}"

KUBECTL_ATE="${KUBECTL_ATE:-$(command -v kubectl-ate || echo "kubectl-ate")}"

MODE="apply"
SKIP_BUILD="false"
SKIP_PUBSUB="false"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run)
      MODE="dry-run"
      shift
      ;;
    --teardown)
      MODE="teardown"
      shift
      ;;
    --skip-build)
      SKIP_BUILD="true"
      shift
      ;;
    --skip-pubsub)
      SKIP_PUBSUB="true"
      shift
      ;;
    --frontend)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: --frontend requires a value (librechat|adk-web|kagent)" >&2
        exit 1
      fi
      FRONTEND="$2"
      shift 2
      ;;
    *)
      echo "ERROR: unknown argument '$1' (supported: --frontend librechat|adk-web|kagent, --dry-run, --teardown, --skip-build, --skip-pubsub)" >&2
      exit 1
      ;;
  esac
done

case "${FRONTEND}" in
  librechat|adk-web|kagent) ;;
  *)
    echo "ERROR: unsupported FRONTEND '${FRONTEND}' (supported: librechat, adk-web, kagent)" >&2
    exit 1
    ;;
esac

export PROJECT_ID CLUSTER_NAME NAMESPACE ADK_NAMESPACE KAGENT_NAMESPACE ATESPACE ACTOR_TEMPLATE MODEL_NAME
export EPP_URL ATE_API_ENDPOINT ATENET_ADDR
export REQ_TOPIC REQ_SUB RES_TOPIC RES_SUB PUBSUB_SA_NAME PUBSUB_GSA_EMAIL
export EXEC_ACTOR_IMAGE TOOL_EXECUTOR_IMAGE INFER_GATEWAY_IMAGE CHAT_GATEWAY_IMAGE ADK_WEB_IMAGE
export XPLANE_IMAGE ATEAPI_BRIDGE_IMAGE ATEWORKER_GVISOR_IMAGE
export LIBRECHAT_IMAGE MONGODB_IMAGE LIBRECHAT_DOMAIN_CLIENT LIBRECHAT_DOMAIN_SERVER

VARS='${PROJECT_ID} ${CLUSTER_NAME} ${NAMESPACE} ${ADK_NAMESPACE} ${KAGENT_NAMESPACE} ${ATESPACE} ${ACTOR_TEMPLATE} ${MODEL_NAME} ${EPP_URL} ${ATE_API_ENDPOINT} ${ATENET_ADDR} ${REQ_TOPIC} ${REQ_SUB} ${RES_TOPIC} ${RES_SUB} ${PUBSUB_SA_NAME} ${PUBSUB_GSA_EMAIL} ${EXEC_ACTOR_IMAGE} ${TOOL_EXECUTOR_IMAGE} ${INFER_GATEWAY_IMAGE} ${CHAT_GATEWAY_IMAGE} ${ADK_WEB_IMAGE} ${XPLANE_IMAGE} ${ATEAPI_BRIDGE_IMAGE} ${ATEWORKER_GVISOR_IMAGE} ${LIBRECHAT_IMAGE} ${MONGODB_IMAGE} ${LIBRECHAT_DOMAIN_CLIENT} ${LIBRECHAT_DOMAIN_SERVER}'

render_file() {
  local src="$1"
  local rendered
  if command -v envsubst >/dev/null 2>&1; then
    rendered="$(envsubst "${VARS}" < "${src}")"
  else
    rendered="$(python3 -c '
import os, re, sys
text = open(sys.argv[1], encoding="utf-8").read()
print(re.sub(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}", lambda m: os.environ.get(m.group(1), m.group(0)), text))
' "${src}")"
  fi
  if grep -qE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' <<< "${rendered}"; then
    echo "ERROR: unresolved template variable(s) in $(basename "${src}"):" >&2
    grep -nE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' <<< "${rendered}" >&2
    exit 1
  fi
  printf '%s\n' "${rendered}"
}

BASE_MANIFESTS=(
  "${SCRIPT_DIR}/00-namespace-and-pool.yaml"
  "${SCRIPT_DIR}/01-llmd-async-and-gateway.yaml"
  "${SCRIPT_DIR}/02-tool-executor-and-xplane.yaml"
)

if [[ "${MODE}" == "dry-run" ]]; then
  for m in "${BASE_MANIFESTS[@]}"; do
    printf '%s\n' "---" "# Rendered: $(basename "${m}")"
    render_file "${m}"
  done
  case "${FRONTEND}" in
    librechat)
      printf '%s\n' "---" "# Rendered: 03-chat-gateway-and-librechat.yaml"
      render_file "${SCRIPT_DIR}/03-chat-gateway-and-librechat.yaml"
      ;;
    adk-web)
      printf '%s\n' "---" "# Rendered: frontends/adk-web/adk-web.yaml"
      render_file "${DEMO_DIR}/frontends/adk-web/adk-web.yaml"
      ;;
    kagent)
      printf '%s\n' "---" "# Rendered: 03-chat-gateway-and-librechat.yaml (topo2-chat-gateway)"
      render_file "${SCRIPT_DIR}/03-chat-gateway-and-librechat.yaml"
      printf '%s\n' "---" "# Rendered: frontends/kagent/values.yaml"
      render_file "${DEMO_DIR}/frontends/kagent/values.yaml"
      printf '%s\n' "---" "# Rendered: frontends/kagent/kagent-topo2-agent.yaml"
      render_file "${DEMO_DIR}/frontends/kagent/kagent-topo2-agent.yaml"
      ;;
  esac
  exit 0
fi

if ! command -v kubectl >/dev/null 2>&1; then
  echo "ERROR: required command 'kubectl' not found in PATH" >&2
  exit 1
fi

KCTL=(kubectl)
if [[ -n "${KUBE_CONTEXT}" ]]; then
  KCTL+=(--context="${KUBE_CONTEXT}")
fi

if [[ "${MODE}" == "teardown" ]]; then
  echo "==> Removing Topology 2 frontend (${FRONTEND}) and control plane from ${NAMESPACE}..."
  case "${FRONTEND}" in
    librechat)
      render_file "${SCRIPT_DIR}/03-chat-gateway-and-librechat.yaml" | "${KCTL[@]}" delete --ignore-not-found=true -f -
      ;;
    adk-web)
      render_file "${DEMO_DIR}/frontends/adk-web/adk-web.yaml" | "${KCTL[@]}" delete --ignore-not-found=true -f -
      ;;
    kagent)
      render_file "${DEMO_DIR}/frontends/kagent/kagent-topo2-agent.yaml" | "${KCTL[@]}" delete --ignore-not-found=true -f -
      if command -v helm >/dev/null 2>&1; then
        helm_args=(--namespace "${KAGENT_NAMESPACE}")
        if [[ -n "${KUBE_CONTEXT}" ]]; then
          helm_args+=(--kube-context "${KUBE_CONTEXT}")
        fi
        helm "${helm_args[@]}" uninstall kagent >/dev/null 2>&1 || true
      fi
      render_file "${SCRIPT_DIR}/03-chat-gateway-and-librechat.yaml" | "${KCTL[@]}" delete --ignore-not-found=true -f -
      ;;
  esac
  for m in "${BASE_MANIFESTS[@]}"; do
    render_file "${m}" | "${KCTL[@]}" delete --ignore-not-found=true -f -
  done
  exit 0
fi

if [[ "${PROJECT_ID}" == "your-gcp-project-id" ]]; then
  echo "ERROR: set PROJECT_ID to your GCP project ID before deploying live" >&2
  exit 1
fi

if [[ "${SKIP_BUILD}" != "true" ]]; then
  echo "==> [1/5] Building and pushing Topology 2 images to ${IMAGE_REGISTRY} (tag=${IMAGE_TAG})"
  if ! command -v docker >/dev/null 2>&1; then
    echo "ERROR: docker not found in PATH (pass --skip-build if images already exist)" >&2
    exit 1
  fi
  (
    cd "${DEMO_DIR}"
    docker build -f exec-actor/Dockerfile -t "${EXEC_ACTOR_IMAGE}" .
    docker build -f tool-executor/Dockerfile -t "${TOOL_EXECUTOR_IMAGE}" .
    docker build -f infer-gateway/Dockerfile -t "${INFER_GATEWAY_IMAGE}" .
    docker build -f chat-gateway/Dockerfile -t "${CHAT_GATEWAY_IMAGE}" .
    docker push "${EXEC_ACTOR_IMAGE}"
    docker push "${TOOL_EXECUTOR_IMAGE}"
    docker push "${INFER_GATEWAY_IMAGE}"
    docker push "${CHAT_GATEWAY_IMAGE}"
    if [[ "${FRONTEND}" == "adk-web" ]]; then
      docker build -t "${ADK_WEB_IMAGE}" frontends/adk-web
      docker push "${ADK_WEB_IMAGE}"
    fi
  )
else
  echo "==> [1/5] Skipping Docker build/push (--skip-build)"
fi

if [[ "${SKIP_PUBSUB}" != "true" ]]; then
  echo "==> [2/5] Setting up GCP Cloud Pub/Sub & Workload Identity IAM"
  PROJECT_ID="${PROJECT_ID}" NAMESPACE="${NAMESPACE}" \
    REQ_TOPIC="${REQ_TOPIC}" REQ_SUB="${REQ_SUB}" \
    RES_TOPIC="${RES_TOPIC}" RES_SUB="${RES_SUB}" \
    PUBSUB_SA_NAME="${PUBSUB_SA_NAME}" PUBSUB_GSA_EMAIL="${PUBSUB_GSA_EMAIL}" \
    bash "${SCRIPT_DIR}/setup-pubsub.sh"
else
  echo "==> [2/5] Skipping Pub/Sub setup (--skip-pubsub)"
fi

echo "==> [3/5] Applying namespace, ServiceAccounts, and fixed-capacity WorkerPool"
render_file "${SCRIPT_DIR}/00-namespace-and-pool.yaml" | "${KCTL[@]}" apply -f -

echo "==> [4/5] Registering Agent Substrate atespace '${ATESPACE}', AccessPolicy, SPIFFE allowlist, and ActorTemplate '${ACTOR_TEMPLATE}'"
python3 - "${KUBE_CONTEXT}" "${NAMESPACE}" <<'PY'
import json, subprocess, sys

ctx, ns = sys.argv[1], sys.argv[2]
needed = [
    f"spiffe://cluster.local/ns/{ns}/sa/tool-executor",
]
base_cmd = ["kubectl"] + ([f"--context={ctx}"] if ctx else [])
raw = subprocess.check_output(
    base_cmd + ["-n", "ate-system", "get", "deploy", "atenet-router", "-o", "json"],
    text=True,
)
dep = json.loads(raw)
args = dep["spec"]["template"]["spec"]["containers"][0]["args"]
changed = False
for i, a in enumerate(args):
    if a.startswith("--ingress-allowed-spiffe-ids="):
        cur = [x.strip() for x in a.split("=", 1)[1].split(",") if x.strip()]
        for spiffe in needed:
            if spiffe not in cur:
                cur.append(spiffe)
                changed = True
        args[i] = "--ingress-allowed-spiffe-ids=" + ",".join(cur)
        break
if changed:
    patch = json.dumps([{"op": "replace", "path": "/spec/template/spec/containers/0/args", "value": args}])
    subprocess.check_call(base_cmd + ["-n", "ate-system", "patch", "deploy", "atenet-router", "--type=json", "-p", patch])
    subprocess.check_call(base_cmd + ["-n", "ate-system", "rollout", "status", "deploy/atenet-router", "--timeout=120s"])
PY

if ! command -v "${KUBECTL_ATE}" >/dev/null 2>&1 && [[ ! -x "${KUBECTL_ATE}" ]]; then
  echo "ERROR: kubectl-ate not found at ${KUBECTL_ATE}" >&2
  exit 1
fi

KATE=("${KUBECTL_ATE}")
if [[ -n "${KUBE_CONTEXT}" ]]; then
  KATE+=(--context="${KUBE_CONTEXT}")
fi

"${KATE[@]}" get atespace "${ATESPACE}" >/dev/null 2>&1 || "${KATE[@]}" create atespace "${ATESPACE}"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

cat > "${TMP_DIR}/access-policy.yaml" <<EOF
metadata:
  name: default
bindings:
  - role: editor
    members:
      - user:system:serviceaccount:${NAMESPACE}:xplane
      - user:system:serviceaccount:${NAMESPACE}:tool-executor
      - user:system:serviceaccount:${NAMESPACE}:topo2-chat-gateway
      - user:system:serviceaccount:${NAMESPACE}:topo2-adk-web
EOF

"${KATE[@]}" delete access-policy default -a "${ATESPACE}" >/dev/null 2>&1 || true
"${KATE[@]}" create access-policy -a "${ATESPACE}" -f "${TMP_DIR}/access-policy.yaml"

cat > "${TMP_DIR}/actor-template.json" <<EOF
{
  "metadata": {"atespace": "${ATESPACE}", "name": "${ACTOR_TEMPLATE}"},
  "workerSelector": {"matchLabels": {"workload": "${ATESPACE}"}},
  "containers": [{
    "name": "exec-actor",
    "image": "${EXEC_ACTOR_IMAGE}",
    "env": [
      {"name": "EXEC_ACTOR_ADDR", "value": ":80"},
      {"name": "EXEC_ACTOR_READY_ADDR", "value": ":8081"},
      {"name": "EXEC_ACTOR_MODE", "value": "actor"},
      {"name": "WORKSPACE_DIR", "value": "/workspace"}
    ],
    "wakeupProbe": {
      "httpGet": {"path": "/ready", "port": 8081},
      "timeoutSeconds": 30
    }
  }],
  "resources": {"limits": {"cpuMillicores": 2000, "memoryBytes": 4294967296}},
  "snapshotConfig": {
    "preferredFidelity": "SNAPSHOT_FIDELITY_MEMORY",
    "goldenSnapshotConfig": {"mode": "GOLDEN_SNAPSHOT_MODE_ENABLED"}
  }
}
EOF

if "${KATE[@]}" get actor-template -a "${ATESPACE}" "${ACTOR_TEMPLATE}" >/dev/null 2>&1; then
  echo "    [ok] ActorTemplate ${ATESPACE}/${ACTOR_TEMPLATE} already registered"
else
  "${KATE[@]}" create actor-template -a "${ATESPACE}" -f "${TMP_DIR}/actor-template.json"
fi

echo "==> [5/5] Deploying inference plane, execution plane, xplane, and frontend (${FRONTEND})"
render_file "${SCRIPT_DIR}/01-llmd-async-and-gateway.yaml" | "${KCTL[@]}" apply -f -
render_file "${SCRIPT_DIR}/02-tool-executor-and-xplane.yaml" | "${KCTL[@]}" apply -f -

case "${FRONTEND}" in
  librechat)
    render_file "${SCRIPT_DIR}/03-chat-gateway-and-librechat.yaml" | "${KCTL[@]}" apply -f -
    "${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/topo2-chat-gateway --timeout=180s
    "${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/librechat-mongodb --timeout=180s
    "${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/librechat-topo2 --timeout=180s
    echo "==> LibreChat ready. Expose locally with:"
    echo "    kubectl -n ${NAMESPACE} port-forward svc/librechat-topo2 3080:3080"
    ;;
  adk-web)
    render_file "${DEMO_DIR}/frontends/adk-web/adk-web.yaml" | "${KCTL[@]}" apply -f -
    "${KCTL[@]}" -n "${ADK_NAMESPACE}" rollout status deployment/topo2-adk-web --timeout=300s
    echo "==> ADK Web ready. Expose locally with:"
    echo "    kubectl -n ${ADK_NAMESPACE} port-forward svc/topo2-adk-web 8000:8000"
    ;;
  kagent)
    if ! command -v helm >/dev/null 2>&1; then
      echo "ERROR: FRONTEND=kagent requires 'helm' in PATH" >&2
      exit 1
    fi
    render_file "${SCRIPT_DIR}/03-chat-gateway-and-librechat.yaml" | "${KCTL[@]}" apply -f -
    render_file "${DEMO_DIR}/frontends/kagent/values.yaml" > "${TMP_DIR}/kagent-values.yaml"
    helm_ctx=()
    if [[ -n "${KUBE_CONTEXT}" ]]; then
      helm_ctx=(--kube-context "${KUBE_CONTEXT}")
    fi
    if ! "${KCTL[@]}" get crd agents.kagent.dev >/dev/null 2>&1; then
      helm "${helm_ctx[@]}" upgrade --install kagent-crds oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds \
        --version "${KAGENT_VERSION}" --namespace "${KAGENT_NAMESPACE}" --create-namespace
    fi
    helm "${helm_ctx[@]}" upgrade --install kagent oci://ghcr.io/kagent-dev/kagent/helm/kagent \
      --version "${KAGENT_VERSION}" --namespace "${KAGENT_NAMESPACE}" --create-namespace \
      -f "${TMP_DIR}/kagent-values.yaml" --wait --timeout 5m
    render_file "${DEMO_DIR}/frontends/kagent/kagent-topo2-agent.yaml" | "${KCTL[@]}" apply -f -
    echo "==> kagent ready. Expose locally with:"
    echo "    kubectl -n ${KAGENT_NAMESPACE} port-forward svc/kagent-ui 8082:8080"
    ;;
esac
