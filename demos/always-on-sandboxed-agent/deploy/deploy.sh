#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Idempotent Kubernetes deployment script for Always-On Sandboxed Agent.
# Always deploys the shared headless `session-router` (`deploy/session-router.yaml`)
# plus the single selected frontend (`FRONTEND` env var or `--frontend`, default: `librechat`):
#   - `librechat` (default): LibreChat (MIT) + MongoDB (`frontends/librechat/librechat.yaml`)
#   - `adk-web`: Google ADK Web (`frontends/adk-web/adk-web.yaml`)
#   - `kagent`: CNCF kagent A2A BYO bridge (`frontends/kagent/`)
# Supports `--frontend librechat|kagent|adk-web`, `--dry-run`, and `--teardown`.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEMO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

NAMESPACE="${NAMESPACE:-llm-d-agent-substrate}"
ADK_NAMESPACE="${ADK_NAMESPACE:-${NAMESPACE}}"
KAGENT_NAMESPACE="${KAGENT_NAMESPACE:-kagent}"
KAGENT_VERSION="${KAGENT_VERSION:-0.10.7}"
FRONTEND="${FRONTEND:-librechat}"

INTERACTIVE_ATESPACE="${INTERACTIVE_ATESPACE:-agent-hermes-interactive}"
ACTOR_TEMPLATE="${ACTOR_TEMPLATE:-hermes-interactive}"
MODEL_NAME="${MODEL_NAME:-Qwen/Qwen3-32B}"
GUIDE_NAME="${GUIDE_NAME:-agent-substrate}"

IMAGE_REPO="${IMAGE_REPO:-your-registry.example.com/your-project/llmd-demos}"
IMAGE_TAG="${IMAGE_TAG:-latest}"
SESSION_ROUTER_IMAGE="${SESSION_ROUTER_IMAGE:-${IMAGE_REPO}/session-router:${IMAGE_TAG}}"
LIBRECHAT_IMAGE="${LIBRECHAT_IMAGE:-ghcr.io/danny-avila/librechat:latest}"
MONGODB_IMAGE="${MONGODB_IMAGE:-mongo:7}"
ADK_WEB_IMAGE="${ADK_WEB_IMAGE:-python:3.12-slim}"
LIBRECHAT_DOMAIN_CLIENT="${LIBRECHAT_DOMAIN_CLIENT:-http://localhost:3080}"
LIBRECHAT_DOMAIN_SERVER="${LIBRECHAT_DOMAIN_SERVER:-http://localhost:3080}"

GATEWAY_ATE_API_ENDPOINT="${GATEWAY_ATE_API_ENDPOINT:-api.ate-system.svc:443}"
ATENET_ADDR="${ATENET_ADDR:-atenet-router.ate-system.svc:443}"

MODE="apply"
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
    --frontend)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: --frontend requires a value (librechat|kagent|adk-web)" >&2
        exit 1
      fi
      FRONTEND="$2"
      shift 2
      ;;
    *)
      echo "ERROR: unknown argument '$1' (supported: --frontend librechat|kagent|adk-web, --dry-run, --teardown)" >&2
      exit 1
      ;;
  esac
done

case "${FRONTEND}" in
  librechat|kagent|adk-web) ;;
  *)
    echo "ERROR: unsupported FRONTEND '${FRONTEND}' (supported: librechat, kagent, adk-web)" >&2
    exit 1
    ;;
esac

export NAMESPACE ADK_NAMESPACE KAGENT_NAMESPACE
export SESSION_ROUTER_IMAGE LIBRECHAT_IMAGE MONGODB_IMAGE ADK_WEB_IMAGE
export LIBRECHAT_DOMAIN_CLIENT LIBRECHAT_DOMAIN_SERVER
export GATEWAY_ATE_API_ENDPOINT ATENET_ADDR
export INTERACTIVE_ATESPACE ACTOR_TEMPLATE MODEL_NAME GUIDE_NAME

VARS='${NAMESPACE} ${ADK_NAMESPACE} ${KAGENT_NAMESPACE} ${SESSION_ROUTER_IMAGE} ${LIBRECHAT_IMAGE} ${MONGODB_IMAGE} ${ADK_WEB_IMAGE} ${LIBRECHAT_DOMAIN_CLIENT} ${LIBRECHAT_DOMAIN_SERVER} ${GATEWAY_ATE_API_ENDPOINT} ${ATENET_ADDR} ${INTERACTIVE_ATESPACE} ${ACTOR_TEMPLATE} ${MODEL_NAME} ${GUIDE_NAME}'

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

if [[ "${MODE}" == "dry-run" ]]; then
  render_file "${SCRIPT_DIR}/session-router.yaml"
  echo "---"
  case "${FRONTEND}" in
    librechat)
      render_file "${DEMO_DIR}/frontends/librechat/librechat.yaml"
      ;;
    adk-web)
      render_file "${DEMO_DIR}/frontends/adk-web/adk-web.yaml"
      ;;
    kagent)
      render_file "${DEMO_DIR}/frontends/kagent/values.yaml"
      echo "---"
      render_file "${DEMO_DIR}/frontends/kagent/kagent-agent.yaml"
      ;;
  esac
  exit 0
fi

if ! command -v kubectl >/dev/null 2>&1; then
  echo "ERROR: required command 'kubectl' not found in PATH" >&2
  exit 1
fi

if [[ "${MODE}" == "teardown" ]]; then
  case "${FRONTEND}" in
    librechat)
      echo "==> Removing LibreChat + MongoDB from namespace ${NAMESPACE}..."
      render_file "${DEMO_DIR}/frontends/librechat/librechat.yaml" | kubectl -n "${NAMESPACE}" delete --ignore-not-found=true -f -
      ;;
    adk-web)
      echo "==> Removing Google ADK Web from namespace ${ADK_NAMESPACE}..."
      render_file "${DEMO_DIR}/frontends/adk-web/adk-web.yaml" | kubectl -n "${ADK_NAMESPACE}" delete --ignore-not-found=true -f -
      ;;
    kagent)
      echo "==> Removing kagent Agent CR and A2A bridge from namespace ${KAGENT_NAMESPACE}..."
      render_file "${DEMO_DIR}/frontends/kagent/kagent-agent.yaml" | kubectl delete --ignore-not-found=true -f -
      if command -v helm >/dev/null 2>&1; then
        helm -n "${KAGENT_NAMESPACE}" uninstall kagent >/dev/null 2>&1 || true
      fi
      ;;
  esac
  echo "==> Removing shared session-router from namespace ${NAMESPACE}..."
  render_file "${SCRIPT_DIR}/session-router.yaml" | kubectl -n "${NAMESPACE}" delete --ignore-not-found=true -f -
  exit 0
fi

if ! kubectl get namespace "${NAMESPACE}" >/dev/null 2>&1; then
  echo "ERROR: cannot access namespace '${NAMESPACE}'. Create it or check cluster credentials first." >&2
  exit 1
fi

if [[ "${FRONTEND}" == "kagent" ]] && ! command -v helm >/dev/null 2>&1; then
  echo "ERROR: FRONTEND=kagent requires 'helm' in PATH" >&2
  exit 1
fi

echo "==> Applying shared session-router to namespace ${NAMESPACE} (atespace=${INTERACTIVE_ATESPACE})..."
render_file "${SCRIPT_DIR}/session-router.yaml" | kubectl -n "${NAMESPACE}" apply -f -
kubectl -n "${NAMESPACE}" rollout status deployment/session-router --timeout=180s

case "${FRONTEND}" in
  librechat)
    echo "==> Applying LibreChat + MongoDB frontend to namespace ${NAMESPACE}..."
    render_file "${DEMO_DIR}/frontends/librechat/librechat.yaml" | kubectl -n "${NAMESPACE}" apply -f -

    echo "==> Waiting for LibreChat + MongoDB rollouts in ${NAMESPACE}..."
    kubectl -n "${NAMESPACE}" rollout status deployment/mongodb --timeout=180s
    kubectl -n "${NAMESPACE}" rollout status deployment/librechat --timeout=180s

    echo "==> Deployment complete. Expose LibreChat locally with:"
    echo "    kubectl -n ${NAMESPACE} port-forward svc/librechat 3080:3080"
    echo "    Open http://localhost:3080"
    ;;
  adk-web)
    kubectl create namespace "${ADK_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
    echo "==> Applying Google ADK Web frontend to namespace ${ADK_NAMESPACE} (session-router in ${NAMESPACE})..."
    render_file "${DEMO_DIR}/frontends/adk-web/adk-web.yaml" | kubectl -n "${ADK_NAMESPACE}" apply -f -
    kubectl -n "${ADK_NAMESPACE}" rollout status deployment/adk-web --timeout=300s
    echo "==> ADK Web ready. Expose locally with:"
    echo "    kubectl -n ${ADK_NAMESPACE} port-forward svc/adk-web 8083:8000"
    echo "    Open http://localhost:8083/dev-ui/"
    ;;
  kagent)
    if ! kubectl get crd agents.kagent.dev >/dev/null 2>&1; then
      echo "==> Installing kagent-crds ${KAGENT_VERSION} into ${KAGENT_NAMESPACE}..."
      helm upgrade --install kagent-crds \
        oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds \
        --version "${KAGENT_VERSION}" \
        --namespace "${KAGENT_NAMESPACE}" \
        --create-namespace
    else
      kubectl create namespace "${KAGENT_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
    fi
    TMP_VALUES="$(mktemp -t kagent-values-XXXXXX.yaml)"
    trap 'rm -f "${TMP_VALUES}"' EXIT
    render_file "${DEMO_DIR}/frontends/kagent/values.yaml" > "${TMP_VALUES}"
    echo "==> Installing kagent ${KAGENT_VERSION} into namespace ${KAGENT_NAMESPACE}..."
    helm upgrade --install kagent \
      oci://ghcr.io/kagent-dev/kagent/helm/kagent \
      --version "${KAGENT_VERSION}" \
      --namespace "${KAGENT_NAMESPACE}" \
      -f "${TMP_VALUES}" \
      --wait --timeout 5m
    echo "==> Applying kagent A2A bridge and Agent CR in ${KAGENT_NAMESPACE}..."
    render_file "${DEMO_DIR}/frontends/kagent/kagent-agent.yaml" | kubectl apply -f -
    kubectl -n "${KAGENT_NAMESPACE}" rollout status deployment/always-on-agent --timeout=180s
    echo "==> kagent ready. Expose locally with:"
    echo "    kubectl -n ${KAGENT_NAMESPACE} port-forward svc/kagent-ui 8082:8080"
    echo "    Open http://localhost:8082"
    ;;
esac
