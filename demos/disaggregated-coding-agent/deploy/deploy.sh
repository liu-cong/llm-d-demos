#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Idempotent Kubernetes deployment script for the Disaggregated Coding Agent
# (Topology 2 Part 1: zero custom Go services).
#
# Routes inference directly to upstream llm-d EPP (${EPP_URL}/v1) and
# sandboxed tool calls directly to upstream agent-substrate/env (`ate-env-api`)
# native Streamable HTTP MCP (${ATE_ENV_URL}/v1alpha/envs/${ENV_ID}/mcp).
#
# Supports:
#   --frontend librechat|adk-web|kagent   (default: librechat)
#   --dry-run                             Render manifests offline and verify vars
#   --teardown                            Delete deployed workloads
#   --skip-build                          Skip adk-web container image build/push
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEMO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

KUBE_CONTEXT="${KUBE_CONTEXT:-}"
NAMESPACE="${NAMESPACE:-topo2-agent}"
ADK_NAMESPACE="${ADK_NAMESPACE:-${NAMESPACE}}"
KAGENT_NAMESPACE="${KAGENT_NAMESPACE:-kagent}"
KAGENT_VERSION="${KAGENT_VERSION:-0.10.7}"
ATESPACE="${ATESPACE:-ate-env}"
ENV_ID="${ENV_ID:-topo2-sandbox}"
MODEL_NAME="${MODEL_NAME:-Qwen/Qwen3-32B}"
FRONTEND="${FRONTEND:-librechat}"

EPP_URL="${EPP_URL:-http://agent-substrate-epp.llm-d-agent-substrate.svc.cluster.local:80}"
ATE_ENV_URL="${ATE_ENV_URL:-http://ate-env-api.ate-env.svc.cluster.local:7777}"

IMAGE_REGISTRY="${IMAGE_REGISTRY:-${IMAGE_REPO:-your-registry.example.com/your-project/llmd-demos}}"
IMAGE_TAG="${IMAGE_TAG:-latest}"
ADK_WEB_IMAGE="${ADK_WEB_IMAGE:-${IMAGE_REGISTRY}/topo2-adk-web:${IMAGE_TAG}}"
ATEWORKER_GVISOR_IMAGE="${ATEWORKER_GVISOR_IMAGE:-ghcr.io/agent-substrate/substrate/ateworker-gvisor:v1.0.0}"

LIBRECHAT_IMAGE="${LIBRECHAT_IMAGE:-ghcr.io/danny-avila/librechat:latest}"
MONGODB_IMAGE="${MONGODB_IMAGE:-mongo:7}"
LIBRECHAT_DOMAIN_CLIENT="${LIBRECHAT_DOMAIN_CLIENT:-http://localhost:3080}"
LIBRECHAT_DOMAIN_SERVER="${LIBRECHAT_DOMAIN_SERVER:-http://localhost:3080}"

MODE="apply"
SKIP_BUILD="false"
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
    --frontend)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: --frontend requires a value (librechat|adk-web|kagent)" >&2
        exit 1
      fi
      FRONTEND="$2"
      shift 2
      ;;
    *)
      echo "ERROR: unknown argument '$1' (supported: --frontend librechat|adk-web|kagent, --dry-run, --teardown, --skip-build)" >&2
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

export NAMESPACE ADK_NAMESPACE KAGENT_NAMESPACE ATESPACE ENV_ID MODEL_NAME
export EPP_URL ATE_ENV_URL
export ADK_WEB_IMAGE ATEWORKER_GVISOR_IMAGE
export LIBRECHAT_IMAGE MONGODB_IMAGE LIBRECHAT_DOMAIN_CLIENT LIBRECHAT_DOMAIN_SERVER

VARS='${NAMESPACE} ${ADK_NAMESPACE} ${KAGENT_NAMESPACE} ${ATESPACE} ${ENV_ID} ${MODEL_NAME} ${EPP_URL} ${ATE_ENV_URL} ${ADK_WEB_IMAGE} ${ATEWORKER_GVISOR_IMAGE} ${LIBRECHAT_IMAGE} ${MONGODB_IMAGE} ${LIBRECHAT_DOMAIN_CLIENT} ${LIBRECHAT_DOMAIN_SERVER}'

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
)

if [[ "${MODE}" == "dry-run" ]]; then
  for m in "${BASE_MANIFESTS[@]}"; do
    printf '%s\n' "---" "# Rendered: $(basename "${m}")"
    render_file "${m}"
  done
  case "${FRONTEND}" in
    librechat)
      printf '%s\n' "---" "# Rendered: 01-librechat.yaml"
      render_file "${SCRIPT_DIR}/01-librechat.yaml"
      ;;
    adk-web)
      printf '%s\n' "---" "# Rendered: frontends/adk-web/adk-web.yaml"
      render_file "${DEMO_DIR}/frontends/adk-web/adk-web.yaml"
      ;;
    kagent)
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
  echo "==> Removing Topology 2 frontend (${FRONTEND}) and pool resources from ${NAMESPACE}..."
  case "${FRONTEND}" in
    librechat)
      render_file "${SCRIPT_DIR}/01-librechat.yaml" | "${KCTL[@]}" delete --ignore-not-found=true -f -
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
      ;;
  esac
  for m in "${BASE_MANIFESTS[@]}"; do
    render_file "${m}" | "${KCTL[@]}" delete --ignore-not-found=true -f -
  done
  exit 0
fi

if [[ "${FRONTEND}" == "adk-web" && "${SKIP_BUILD}" != "true" ]]; then
  echo "==> [1/3] Building and pushing ADK Web frontend image (${ADK_WEB_IMAGE})"
  if ! command -v docker >/dev/null 2>&1; then
    echo "ERROR: docker not found in PATH (pass --skip-build if image already exists)" >&2
    exit 1
  fi
  (
    cd "${DEMO_DIR}"
    docker build -t "${ADK_WEB_IMAGE}" frontends/adk-web
    docker push "${ADK_WEB_IMAGE}"
  )
else
  echo "==> [1/3] Skipping container build (zero custom Go services; FRONTEND=${FRONTEND})"
fi

echo "==> [2/3] Applying namespace and fixed-capacity gVisor WorkerPool (${NAMESPACE})"
render_file "${SCRIPT_DIR}/00-namespace-and-pool.yaml" | "${KCTL[@]}" apply -f -

if ! "${KCTL[@]}" -n ate-env get svc ate-env-api >/dev/null 2>&1; then
  echo "WARNING: svc/ate-env-api not found in namespace 'ate-env'. Ensure upstream agent-substrate/env is deployed and reachable at ${ATE_ENV_URL}, and create env '${ENV_ID}' via 'ate-env create ${ENV_ID}'." >&2
fi

echo "==> [3/3] Deploying frontend (${FRONTEND}) -> EPP=${EPP_URL}/v1, MCP=${ATE_ENV_URL}/v1alpha/envs/${ENV_ID}/mcp"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

case "${FRONTEND}" in
  librechat)
    render_file "${SCRIPT_DIR}/01-librechat.yaml" | "${KCTL[@]}" apply -f -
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
