#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Idempotent Kubernetes deployment script for Cross-Plane Disaggregated Agent
# Optimization (Topology 2, Part 2).
#
# Layers the xplane orchestrator (ServiceAccount, Deployment, Service),
# cross-plane O1-O4 optimization overlay, topo2-stateless-pool, and
# bench-driver on top of ../disaggregated-coding-agent/.
#
# Supports:
#   --base-dir <path>                     Path to Part 1 base demo (default: ../disaggregated-coding-agent)
#   --frontend librechat|adk-web|kagent   Frontend passed to base demo (default: librechat)
#   --skip-base                           Apply Part 2 overlay assuming Part 1 is already deployed
#   --include-base                        In --dry-run, also render Part 1 base manifests if present
#   --dry-run                             Render delta manifests offline and verify variables
#   --teardown                            Remove Part 2 delta resources
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEMO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
BASE_DIR="${BASE_DIR:-${DEMO_DIR}/../disaggregated-coding-agent}"

KUBE_CONTEXT="${KUBE_CONTEXT:-}"
PROJECT_ID="${PROJECT_ID:-your-gcp-project-id}"
NAMESPACE="${NAMESPACE:-xplane-topo2}"
ADK_NAMESPACE="${ADK_NAMESPACE:-${NAMESPACE}}"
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

IMAGE_REGISTRY="${IMAGE_REGISTRY:-${IMAGE_REPO:-your-registry.example.com/your-project/llmd-demos}}"
IMAGE_TAG="${IMAGE_TAG:-latest}"
EXEC_ACTOR_IMAGE="${EXEC_ACTOR_IMAGE:-${IMAGE_REGISTRY}/topo2-exec-actor:${IMAGE_TAG}}"
TOOL_EXECUTOR_IMAGE="${TOOL_EXECUTOR_IMAGE:-${IMAGE_REGISTRY}/topo2-tool-executor:${IMAGE_TAG}}"
INFER_GATEWAY_IMAGE="${INFER_GATEWAY_IMAGE:-${IMAGE_REGISTRY}/topo2-infer-gateway:${IMAGE_TAG}}"
XPLANE_IMAGE="${XPLANE_IMAGE:-${IMAGE_REGISTRY}/xplane:${IMAGE_TAG}}"
ATEAPI_BRIDGE_IMAGE="${ATEAPI_BRIDGE_IMAGE:-${IMAGE_REGISTRY}/ateapi-http-bridge:${IMAGE_TAG}}"
BENCH_DRIVER_IMAGE="${BENCH_DRIVER_IMAGE:-${IMAGE_REGISTRY}/topo2-bench-driver:${IMAGE_TAG}}"

TRACELAB_DATASET_FILE="${TRACELAB_DATASET_FILE:-data/replay_sessions.jsonl}"
KUBECTL_ATE="${KUBECTL_ATE:-$(command -v kubectl-ate || echo "kubectl-ate")}"

MODE="apply"
SKIP_BASE="false"
INCLUDE_BASE="false"
TEARDOWN_BASE="false"
BASE_FLAGS=()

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
    --skip-base)
      SKIP_BASE="true"
      shift
      ;;
    --include-base)
      INCLUDE_BASE="true"
      shift
      ;;
    --teardown-base)
      TEARDOWN_BASE="true"
      shift
      ;;
    --skip-build|--skip-pubsub)
      BASE_FLAGS+=("$1")
      shift
      ;;
    --base-dir)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: --base-dir requires a path" >&2
        exit 1
      fi
      BASE_DIR="$2"
      shift 2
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
      echo "ERROR: unknown argument '$1'" >&2
      exit 1
      ;;
  esac
done

export PROJECT_ID NAMESPACE ADK_NAMESPACE ATESPACE ACTOR_TEMPLATE MODEL_NAME
export EPP_URL ATE_API_ENDPOINT ATENET_ADDR
export REQ_TOPIC REQ_SUB RES_TOPIC RES_SUB
export EXEC_ACTOR_IMAGE TOOL_EXECUTOR_IMAGE INFER_GATEWAY_IMAGE XPLANE_IMAGE ATEAPI_BRIDGE_IMAGE BENCH_DRIVER_IMAGE

VARS='${PROJECT_ID} ${NAMESPACE} ${ATESPACE} ${ACTOR_TEMPLATE} ${MODEL_NAME} ${EPP_URL} ${ATE_API_ENDPOINT} ${ATENET_ADDR} ${REQ_TOPIC} ${REQ_SUB} ${RES_TOPIC} ${RES_SUB} ${EXEC_ACTOR_IMAGE} ${TOOL_EXECUTOR_IMAGE} ${INFER_GATEWAY_IMAGE} ${XPLANE_IMAGE} ${ATEAPI_BRIDGE_IMAGE} ${BENCH_DRIVER_IMAGE}'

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

DELTA_MANIFESTS=(
  "${SCRIPT_DIR}/00-stateless-pool-and-bench-driver.yaml"
  "${SCRIPT_DIR}/01-xplane-o1-o4-overlay.yaml"
)

if [[ "${MODE}" == "dry-run" ]]; then
  if [[ "${INCLUDE_BASE}" == "true" ]]; then
    if [[ ! -x "${BASE_DIR}/deploy/deploy.sh" ]]; then
      echo "ERROR: --include-base requested but base script not found at ${BASE_DIR}/deploy/deploy.sh" >&2
      exit 1
    fi
    "${BASE_DIR}/deploy/deploy.sh" --frontend "${FRONTEND}" --dry-run
  fi
  for m in "${DELTA_MANIFESTS[@]}"; do
    printf '%s\n' "---" "# Rendered Part 2 delta: $(basename "${m}")"
    render_file "${m}"
  done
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
  echo "==> Removing Part 2 xplane and cross-plane delta resources from ${NAMESPACE}..."
  render_file "${SCRIPT_DIR}/00-stateless-pool-and-bench-driver.yaml" | "${KCTL[@]}" delete --ignore-not-found=true -f -
  "${KCTL[@]}" -n "${NAMESPACE}" delete deployment xplane --ignore-not-found=true
  "${KCTL[@]}" -n "${NAMESPACE}" delete service xplane --ignore-not-found=true
  "${KCTL[@]}" -n "${NAMESPACE}" delete serviceaccount xplane --ignore-not-found=true
  "${KCTL[@]}" -n "${NAMESPACE}" delete configmap xplane-o1-o4-arms tracelab-replay-dataset --ignore-not-found=true
  if [[ "${TEARDOWN_BASE}" == "true" && -x "${BASE_DIR}/deploy/deploy.sh" ]]; then
    "${BASE_DIR}/deploy/deploy.sh" --frontend "${FRONTEND}" --teardown
  else
    if "${KCTL[@]}" -n "${NAMESPACE}" get deployment topo2-chat-gateway >/dev/null 2>&1; then
      "${KCTL[@]}" -n "${NAMESPACE}" set env deployment/topo2-chat-gateway \
        INFER_URL="http://infer-gateway.${NAMESPACE}.svc.cluster.local:8080" \
        TOOL_URL="http://tool-executor.${NAMESPACE}.svc.cluster.local:8080"
    fi
    if "${KCTL[@]}" -n "${ADK_NAMESPACE}" get deployment topo2-adk-web >/dev/null 2>&1; then
      "${KCTL[@]}" -n "${ADK_NAMESPACE}" set env deployment/topo2-adk-web \
        TOOL_EXECUTOR_URL="http://tool-executor.${NAMESPACE}.svc.cluster.local:8080"
    fi
  fi
  exit 0
fi

if [[ "${SKIP_BASE}" != "true" ]]; then
  if [[ ! -x "${BASE_DIR}/deploy/deploy.sh" ]]; then
    echo "ERROR: base demo not found at ${BASE_DIR}. Pass --base-dir <path> or --skip-base if Part 1 is already deployed." >&2
    exit 1
  fi
  echo "==> [1/4] Deploying Part 1 base Topology 2 stack from ${BASE_DIR} (frontend=${FRONTEND})"
  "${BASE_DIR}/deploy/deploy.sh" --frontend "${FRONTEND}" "${BASE_FLAGS[@]}"
else
  echo "==> [1/4] Skipping Part 1 base deployment (--skip-base)"
fi

echo "==> [2/4] Syncing TraceLab replay dataset ConfigMap in ${NAMESPACE}"
if [[ -f "${TRACELAB_DATASET_FILE}" ]]; then
  TMP_GZ_DIR="$(mktemp -d)"
  trap 'rm -rf "${TMP_GZ_DIR}"' EXIT
  GZ_FILE="${TMP_GZ_DIR}/replay_sessions.jsonl.gz"
  if [[ "${TRACELAB_DATASET_FILE}" == *.gz ]]; then
    cp "${TRACELAB_DATASET_FILE}" "${GZ_FILE}"
  else
    gzip -c -9 "${TRACELAB_DATASET_FILE}" > "${GZ_FILE}"
  fi
  "${KCTL[@]}" -n "${NAMESPACE}" create configmap tracelab-replay-dataset \
    --from-file=replay_sessions.jsonl.gz="${GZ_FILE}" \
    --dry-run=client -o yaml | "${KCTL[@]}" apply -f -
else
  if ! "${KCTL[@]}" -n "${NAMESPACE}" get configmap tracelab-replay-dataset >/dev/null 2>&1; then
    echo "WARNING: ${TRACELAB_DATASET_FILE} not found; creating empty placeholder ConfigMap tracelab-replay-dataset" >&2
    TMP_GZ_DIR="$(mktemp -d)"
    trap 'rm -rf "${TMP_GZ_DIR}"' EXIT
    printf '' | gzip -c > "${TMP_GZ_DIR}/replay_sessions.jsonl.gz"
    "${KCTL[@]}" -n "${NAMESPACE}" create configmap tracelab-replay-dataset \
      --from-file=replay_sessions.jsonl.gz="${TMP_GZ_DIR}/replay_sessions.jsonl.gz" \
      --dry-run=client -o yaml | "${KCTL[@]}" apply -f -
  fi
fi

echo "==> [3/4] Deploying topo2-stateless-pool (O3) and bench-driver"
render_file "${SCRIPT_DIR}/00-stateless-pool-and-bench-driver.yaml" | "${KCTL[@]}" apply -f -

python3 - "${KUBE_CONTEXT}" "${NAMESPACE}" <<'PY'
import json, subprocess, sys

ctx, ns = sys.argv[1], sys.argv[2]
needed = f"spiffe://cluster.local/ns/{ns}/sa/bench-driver"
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
        if needed not in cur:
            cur.append(needed)
            changed = True
            args[i] = "--ingress-allowed-spiffe-ids=" + ",".join(cur)
        break
if changed:
    patch = json.dumps([{"op": "replace", "path": "/spec/template/spec/containers/0/args", "value": args}])
    subprocess.check_call(base_cmd + ["-n", "ate-system", "patch", "deploy", "atenet-router", "--type=json", "-p", patch])
    subprocess.check_call(base_cmd + ["-n", "ate-system", "rollout", "status", "deploy/atenet-router", "--timeout=120s"])
PY

echo "==> [4/4] Introducing xplane, applying O1-O4 overlay, and routing frontends via xplane"
if command -v "${KUBECTL_ATE}" >/dev/null 2>&1 || [[ -x "${KUBECTL_ATE}" ]]; then
  KATE=("${KUBECTL_ATE}")
  if [[ -n "${KUBE_CONTEXT}" ]]; then
    KATE+=(--context="${KUBE_CONTEXT}")
  fi
  TMP_AP_DIR="$(mktemp -d)"
  cat > "${TMP_AP_DIR}/access-policy.yaml" <<EOF
metadata:
  name: default
bindings:
  - role: editor
    members:
      - user:system:serviceaccount:${NAMESPACE}:xplane
      - user:system:serviceaccount:${NAMESPACE}:tool-executor
      - user:system:serviceaccount:${NAMESPACE}:topo2-chat-gateway
      - user:system:serviceaccount:${NAMESPACE}:topo2-adk-web
      - user:system:serviceaccount:${NAMESPACE}:bench-driver
EOF
  "${KATE[@]}" delete access-policy default -a "${ATESPACE}" >/dev/null 2>&1 || true
  "${KATE[@]}" create access-policy -a "${ATESPACE}" -f "${TMP_AP_DIR}/access-policy.yaml"
  rm -rf "${TMP_AP_DIR}"
fi

render_file "${SCRIPT_DIR}/01-xplane-o1-o4-overlay.yaml" | "${KCTL[@]}" apply -f -

"${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/topo2-stateless-pool --timeout=120s
"${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/infer-gateway --timeout=180s
"${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/tool-executor --timeout=180s
"${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/xplane --timeout=180s
"${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/bench-driver --timeout=180s

if "${KCTL[@]}" -n "${NAMESPACE}" get deployment topo2-chat-gateway >/dev/null 2>&1; then
  "${KCTL[@]}" -n "${NAMESPACE}" set env deployment/topo2-chat-gateway \
    INFER_URL="http://xplane.${NAMESPACE}.svc.cluster.local:8080" \
    TOOL_URL="http://xplane.${NAMESPACE}.svc.cluster.local:8080"
  "${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/topo2-chat-gateway --timeout=180s
fi

if "${KCTL[@]}" -n "${ADK_NAMESPACE}" get deployment topo2-adk-web >/dev/null 2>&1; then
  "${KCTL[@]}" -n "${ADK_NAMESPACE}" set env deployment/topo2-adk-web \
    TOOL_EXECUTOR_URL="http://xplane.${NAMESPACE}.svc.cluster.local:8080"
  "${KCTL[@]}" -n "${ADK_NAMESPACE}" rollout status deployment/topo2-adk-web --timeout=180s
fi

echo "==> Part 2 cross-plane overlay deployed. Run the live capacity sweep with:"
echo "    make -C demos/cross-plane-disaggregated-agent benchmark"
