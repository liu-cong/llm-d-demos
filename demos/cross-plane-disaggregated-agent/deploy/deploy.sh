#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Idempotent Kubernetes deployment script for Cross-Plane Disaggregated Agent
# Optimization (Topology 2, Part 2).
#
# Deploys the custom Go cross-plane services (infer-gateway, tool-executor,
# exec-actor), xplane orchestrator (ServiceAccount, Deployment, Service),
# cross-plane O1-O4 optimization overlay, topo2-stateless-pool, and
# bench-driver, optionally layering on top of ../disaggregated-coding-agent/.
#
# Supports:
#   --base-dir <path>                     Path to Part 1 base demo (default: ../disaggregated-coding-agent)
#   --frontend librechat|adk-web|kagent   Frontend passed to base demo (default: librechat)
#   --skip-base                           Deploy Part 2 services/overlay without running Part 1 base deploy
#   --include-base                        In --dry-run, also render Part 1 base manifests if present
#   --skip-build                          Skip building/pushing Go container images
#   --dry-run                             Render manifests offline and verify variables
#   --teardown                            Remove Part 2 resources (add --teardown-base for Part 1)
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEMO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
BASE_DIR="${BASE_DIR:-${DEMO_DIR}/../disaggregated-coding-agent}"

KUBE_CONTEXT="${KUBE_CONTEXT:-}"
NAMESPACE="${NAMESPACE:-topo2-agent}"
ADK_NAMESPACE="${ADK_NAMESPACE:-${NAMESPACE}}"
ATESPACE="${ATESPACE:-topo2-agent}"
ACTOR_TEMPLATE="${ACTOR_TEMPLATE:-topo2-exec-actor}"
MODEL_NAME="${MODEL_NAME:-Qwen/Qwen3-32B}"
FRONTEND="${FRONTEND:-librechat}"

EPP_URL="${EPP_URL:-http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80}"
ATE_API_ENDPOINT="${ATE_API_ENDPOINT:-api.ate-system.svc:443}"
ATENET_ADDR="${ATENET_ADDR:-atenet-router.ate-system.svc:443}"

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
SKIP_BUILD="false"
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
    --skip-build)
      SKIP_BUILD="true"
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

export NAMESPACE ADK_NAMESPACE ATESPACE ACTOR_TEMPLATE MODEL_NAME
export EPP_URL ATE_API_ENDPOINT ATENET_ADDR
export EXEC_ACTOR_IMAGE TOOL_EXECUTOR_IMAGE INFER_GATEWAY_IMAGE XPLANE_IMAGE ATEAPI_BRIDGE_IMAGE BENCH_DRIVER_IMAGE

VARS='${NAMESPACE} ${ATESPACE} ${ACTOR_TEMPLATE} ${MODEL_NAME} ${EPP_URL} ${ATE_API_ENDPOINT} ${ATENET_ADDR} ${EXEC_ACTOR_IMAGE} ${TOOL_EXECUTOR_IMAGE} ${INFER_GATEWAY_IMAGE} ${XPLANE_IMAGE} ${ATEAPI_BRIDGE_IMAGE} ${BENCH_DRIVER_IMAGE}'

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
    printf '%s\n' "---" "# Rendered Part 2: $(basename "${m}")"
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
  echo "==> Removing Part 2 cross-plane services, xplane, and benchmark resources from ${NAMESPACE}..."
  render_file "${SCRIPT_DIR}/01-xplane-o1-o4-overlay.yaml" | "${KCTL[@]}" delete --ignore-not-found=true -f -
  render_file "${SCRIPT_DIR}/00-stateless-pool-and-bench-driver.yaml" | "${KCTL[@]}" delete --ignore-not-found=true -f -
  "${KCTL[@]}" -n "${NAMESPACE}" delete configmap tracelab-replay-dataset --ignore-not-found=true
  if [[ "${TEARDOWN_BASE}" == "true" && -x "${BASE_DIR}/deploy/deploy.sh" ]]; then
    "${BASE_DIR}/deploy/deploy.sh" --frontend "${FRONTEND}" --teardown
  fi
  exit 0
fi

if [[ "${SKIP_BUILD}" != "true" ]]; then
  echo "==> Building and pushing Part 2 Go service images to ${IMAGE_REGISTRY} (tag=${IMAGE_TAG})"
  if ! command -v docker >/dev/null 2>&1; then
    echo "ERROR: docker not found in PATH (pass --skip-build if images already exist)" >&2
    exit 1
  fi
  (
    cd "${DEMO_DIR}"
    docker build -f exec-actor/Dockerfile -t "${EXEC_ACTOR_IMAGE}" .
    docker build -f tool-executor/Dockerfile -t "${TOOL_EXECUTOR_IMAGE}" .
    docker build -f infer-gateway/Dockerfile -t "${INFER_GATEWAY_IMAGE}" .
    docker push "${EXEC_ACTOR_IMAGE}"
    docker push "${TOOL_EXECUTOR_IMAGE}"
    docker push "${INFER_GATEWAY_IMAGE}"
  )
else
  echo "==> Skipping Part 2 Go image build/push (--skip-build)"
fi

if [[ "${SKIP_BASE}" != "true" ]]; then
  if [[ ! -x "${BASE_DIR}/deploy/deploy.sh" ]]; then
    echo "ERROR: base demo not found at ${BASE_DIR}. Pass --base-dir <path> or --skip-base." >&2
    exit 1
  fi
  echo "==> [1/4] Deploying Part 1 base Topology 2 stack from ${BASE_DIR} (frontend=${FRONTEND})"
  "${BASE_DIR}/deploy/deploy.sh" --frontend "${FRONTEND}" "${BASE_FLAGS[@]}"
else
  echo "==> [1/4] Skipping Part 1 base deployment (--skip-base); ensuring namespace ${NAMESPACE}"
  "${KCTL[@]}" create namespace "${NAMESPACE}" --dry-run=client -o yaml | "${KCTL[@]}" apply -f -
  "${KCTL[@]}" label namespace "${NAMESPACE}" ate.dev/api-access=true --overwrite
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

echo "==> [3/4] Deploying topo2-stateless-pool (O3), bench-driver, and SPIFFE allowlist"
render_file "${SCRIPT_DIR}/00-stateless-pool-and-bench-driver.yaml" | "${KCTL[@]}" apply -f -

python3 - "${KUBE_CONTEXT}" "${NAMESPACE}" <<'PY'
import json, subprocess, sys

ctx, ns = sys.argv[1], sys.argv[2]
needed = [
    f"spiffe://cluster.local/ns/{ns}/sa/tool-executor",
    f"spiffe://cluster.local/ns/{ns}/sa/bench-driver",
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

echo "==> [4/4] Registering atespace/ActorTemplate and deploying infer-gateway, tool-executor, and xplane (O1-O4)"
if command -v "${KUBECTL_ATE}" >/dev/null 2>&1 || [[ -x "${KUBECTL_ATE}" ]]; then
  KATE=("${KUBECTL_ATE}")
  if [[ -n "${KUBE_CONTEXT}" ]]; then
    KATE+=(--context="${KUBE_CONTEXT}")
  fi
  "${KATE[@]}" get atespace "${ATESPACE}" >/dev/null 2>&1 || "${KATE[@]}" create atespace "${ATESPACE}"
  TMP_ATE_DIR="$(mktemp -d)"
  cat > "${TMP_ATE_DIR}/access-policy.yaml" <<EOF
metadata:
  name: default
bindings:
  - role: editor
    members:
      - user:system:serviceaccount:${NAMESPACE}:xplane
      - user:system:serviceaccount:${NAMESPACE}:tool-executor
      - user:system:serviceaccount:${NAMESPACE}:bench-driver
EOF
  "${KATE[@]}" delete access-policy default -a "${ATESPACE}" >/dev/null 2>&1 || true
  "${KATE[@]}" create access-policy -a "${ATESPACE}" -f "${TMP_ATE_DIR}/access-policy.yaml"

  cat > "${TMP_ATE_DIR}/actor-template.json" <<EOF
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
    "${KATE[@]}" create actor-template -a "${ATESPACE}" -f "${TMP_ATE_DIR}/actor-template.json"
  fi
  rm -rf "${TMP_ATE_DIR}"
fi

render_file "${SCRIPT_DIR}/01-xplane-o1-o4-overlay.yaml" | "${KCTL[@]}" apply -f -

"${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/topo2-stateless-pool --timeout=120s
"${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/infer-gateway --timeout=180s
"${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/tool-executor --timeout=180s
"${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/xplane --timeout=180s
"${KCTL[@]}" -n "${NAMESPACE}" rollout status deployment/bench-driver --timeout=180s

echo "==> Part 2 cross-plane services and O1-O4 overlay deployed (xplane=http://xplane.${NAMESPACE}.svc.cluster.local:8080). Run the live capacity sweep with:"
echo "    make -C demos/cross-plane-disaggregated-agent benchmark"
