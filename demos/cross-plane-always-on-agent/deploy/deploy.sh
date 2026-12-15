#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Idempotent Kubernetes deployment script for the Cross-Plane Always-On Agent stack
# (router-predictor-proxy, shared xplane CPO in Topology 1 mode, headless session-router,
# MongoDB, and stock MIT-licensed LibreChat).
#
# Supports `--dry-run` (offline manifest render & check) and `--teardown`.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

NAMESPACE="${NAMESPACE:-llm-d-agent-substrate}"
INTERACTIVE_ATESPACE="${INTERACTIVE_ATESPACE:-agent-hermes-interactive}"
ACTOR_TEMPLATE="${ACTOR_TEMPLATE:-hermes-interactive}"
MODEL_NAME="${MODEL_NAME:-Qwen/Qwen3-32B}"
GUIDE_NAME="${GUIDE_NAME:-agent-substrate}"

IMAGE_REPO="${IMAGE_REPO:-${IMAGE_REGISTRY:-your-registry.example.com/your-project/llmd-demos}}"
IMAGE_TAG="${IMAGE_TAG:-latest}"
ROUTER_PREDICTOR_IMAGE="${ROUTER_PREDICTOR_IMAGE:-${IMAGE_REPO}/router-predictor-proxy:${IMAGE_TAG}}"
XPLANE_IMAGE="${XPLANE_IMAGE:-${CPO_IMAGE:-${IMAGE_REPO}/xplane:v0.1.0}}"
SESSION_ROUTER_IMAGE="${SESSION_ROUTER_IMAGE:-${IMAGE_REPO}/session-router:${IMAGE_TAG}}"
LIBRECHAT_IMAGE="${LIBRECHAT_IMAGE:-ghcr.io/danny-avila/librechat:latest}"
MONGODB_IMAGE="${MONGODB_IMAGE:-mongo:7}"
LIBRECHAT_DOMAIN_CLIENT="${LIBRECHAT_DOMAIN_CLIENT:-http://localhost:3080}"
LIBRECHAT_DOMAIN_SERVER="${LIBRECHAT_DOMAIN_SERVER:-http://localhost:3080}"

UPSTREAM_LLMD_URL="${UPSTREAM_LLMD_URL:-http://agent-substrate-epp.${NAMESPACE}.svc:80}"
SESSION_CONTROL_URL="${SESSION_CONTROL_URL:-http://agent-substrate-epp.${NAMESPACE}.svc:9002}"
CPO_ACTOR_BACKEND="${CPO_ACTOR_BACKEND:-ateapi-http}"
ATE_API_ENDPOINT="${ATE_API_ENDPOINT:-https://api.ate-system.svc:443}"
GATEWAY_ATE_API_ENDPOINT="${GATEWAY_ATE_API_ENDPOINT:-api.ate-system.svc:443}"
ATENET_ADDR="${ATENET_ADDR:-atenet-router.ate-system.svc:443}"
WAKE_URL_TEMPLATE="${WAKE_URL_TEMPLATE:-https://${ATENET_ADDR}/actors/%s/ready}"
TRACELAB_DATASET_FILE="${TRACELAB_DATASET_FILE:-data/replay_sessions.jsonl}"

MODE="apply"
case "${1:-}" in
  --dry-run) MODE="dry-run" ;;
  --teardown) MODE="teardown" ;;
  "") ;;
  *)
    echo "ERROR: unknown argument '${1}' (supported: --dry-run, --teardown)" >&2
    exit 1
    ;;
esac

export ROUTER_PREDICTOR_IMAGE XPLANE_IMAGE SESSION_ROUTER_IMAGE LIBRECHAT_IMAGE MONGODB_IMAGE
export LIBRECHAT_DOMAIN_CLIENT LIBRECHAT_DOMAIN_SERVER
export UPSTREAM_LLMD_URL SESSION_CONTROL_URL WAKE_URL_TEMPLATE
export CPO_ACTOR_BACKEND ATE_API_ENDPOINT GATEWAY_ATE_API_ENDPOINT ATENET_ADDR
export INTERACTIVE_ATESPACE ACTOR_TEMPLATE MODEL_NAME GUIDE_NAME

VARS='${ROUTER_PREDICTOR_IMAGE} ${XPLANE_IMAGE} ${SESSION_ROUTER_IMAGE} ${LIBRECHAT_IMAGE} ${MONGODB_IMAGE} ${LIBRECHAT_DOMAIN_CLIENT} ${LIBRECHAT_DOMAIN_SERVER} ${UPSTREAM_LLMD_URL} ${SESSION_CONTROL_URL} ${WAKE_URL_TEMPLATE} ${CPO_ACTOR_BACKEND} ${ATE_API_ENDPOINT} ${GATEWAY_ATE_API_ENDPOINT} ${ATENET_ADDR} ${INTERACTIVE_ATESPACE} ${ACTOR_TEMPLATE} ${MODEL_NAME} ${GUIDE_NAME}'

MANIFESTS=(
  "${SCRIPT_DIR}/01-router-predictor.yaml"
  "${SCRIPT_DIR}/02-cpo.yaml"
  "${SCRIPT_DIR}/03-librechat-and-session-router.yaml"
)

render_manifest() {
  local manifest="$1"
  local rendered
  if command -v envsubst >/dev/null 2>&1; then
    rendered="$(envsubst "${VARS}" < "${manifest}")"
  else
    rendered="$(python3 -c '
import os, re, sys
text = open(sys.argv[1], encoding="utf-8").read()
print(re.sub(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}", lambda m: os.environ.get(m.group(1), m.group(0)), text))
' "${manifest}")"
  fi
  if grep -qE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' <<< "${rendered}"; then
    echo "ERROR: unresolved template variable(s) in $(basename "${manifest}"):" >&2
    grep -nE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' <<< "${rendered}" >&2
    exit 1
  fi
  printf '%s\n' "${rendered}"
}

if [[ "${MODE}" == "dry-run" ]]; then
  for manifest in "${MANIFESTS[@]}"; do
    echo "---"
    render_manifest "${manifest}"
  done
  exit 0
fi

for cmd in kubectl gzip; do
  if ! command -v "${cmd}" >/dev/null 2>&1; then
    echo "ERROR: required command '${cmd}' not found in PATH" >&2
    exit 1
  fi
done

if [[ "${MODE}" == "teardown" ]]; then
  echo "==> Removing cross-plane workloads from namespace ${NAMESPACE}..."
  for manifest in "${MANIFESTS[@]}"; do
    render_manifest "${manifest}" | kubectl -n "${NAMESPACE}" delete --ignore-not-found=true -f -
  done
  kubectl -n "${NAMESPACE}" delete configmap tracelab-replay-dataset --ignore-not-found=true
  exit 0
fi

if ! kubectl get namespace "${NAMESPACE}" >/dev/null 2>&1; then
  echo "ERROR: cannot access namespace '${NAMESPACE}'. Create it or verify cluster auth first." >&2
  exit 1
fi

if [[ -f "${TRACELAB_DATASET_FILE}" ]]; then
  TMP_GZ_DIR="$(mktemp -d)"
  trap 'rm -rf "${TMP_GZ_DIR}"' EXIT
  GZ_FILE="${TMP_GZ_DIR}/replay_sessions.jsonl.gz"
  if [[ "${TRACELAB_DATASET_FILE}" == *.gz ]]; then
    cp "${TRACELAB_DATASET_FILE}" "${GZ_FILE}"
  else
    gzip -c -9 "${TRACELAB_DATASET_FILE}" > "${GZ_FILE}"
  fi
  GZ_BYTES="$(wc -c < "${GZ_FILE}")"
  if (( GZ_BYTES > 700000 )); then
    echo "ERROR: compressed TraceLab dataset (${GZ_BYTES} bytes) too large for Kubernetes 1 MiB ConfigMap limit" >&2
    exit 1
  fi
  echo "==> Syncing ConfigMap tracelab-replay-dataset (${GZ_BYTES} bytes) from ${TRACELAB_DATASET_FILE}"
  kubectl -n "${NAMESPACE}" create configmap tracelab-replay-dataset \
    --from-file=replay_sessions.jsonl.gz="${GZ_FILE}" \
    --dry-run=client -o yaml | kubectl apply -f -
else
  echo "WARNING: ${TRACELAB_DATASET_FILE} not found locally; assuming ConfigMap tracelab-replay-dataset already exists in ${NAMESPACE}." >&2
fi

for manifest in "${MANIFESTS[@]}"; do
  echo "==> Applying $(basename "${manifest}")"
  render_manifest "${manifest}" | kubectl -n "${NAMESPACE}" apply -f -
done

echo "==> Waiting for rollouts in ${NAMESPACE}..."
kubectl -n "${NAMESPACE}" rollout status deployment/router-predictor-proxy --timeout=120s
kubectl -n "${NAMESPACE}" rollout status deployment/cpo --timeout=120s
kubectl -n "${NAMESPACE}" rollout status deployment/mongodb --timeout=180s
kubectl -n "${NAMESPACE}" rollout status deployment/session-router --timeout=180s
kubectl -n "${NAMESPACE}" rollout status deployment/librechat --timeout=180s

echo "==> Deployment complete. Port-forward LibreChat with:"
echo "    kubectl -n ${NAMESPACE} port-forward svc/librechat 3080:3080"
echo "    Import Grafana dashboard: deploy/observability/grafana-cross-plane-dashboard.json"
