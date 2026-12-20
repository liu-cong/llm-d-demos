#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Idempotent Kubernetes deployment script for Always-On Sandboxed Agent.
# Always deploys the shared headless `session-router` (`deploy/session-router.yaml`)
# plus the single selected frontend (`FRONTEND` env var or `--frontend`, no default):
#   - `adk-web`: Google ADK Web (`frontends/adk-web/adk-web.yaml`)
#   - `kagent`: CNCF kagent A2A BYO bridge (`frontends/kagent/`)
#   - `librechat`: LibreChat (MIT) + MongoDB (`frontends/librechat/librechat-config.yaml` + `shared/frontends/librechat/base.yaml`)
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEMO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
REPO_ROOT="$(cd "${DEMO_DIR}/../.." && pwd)"

# shellcheck source=../../shared/deploy/lib.sh
source "${REPO_ROOT}/shared/deploy/lib.sh"

usage() {
  cat <<'EOF'
Usage: deploy/deploy.sh --frontend <adk-web|kagent|librechat> [--dry-run] [--teardown]

Deploys shared session-router plus the selected frontend (no default frontend).

Options:
  --frontend <name>   Required frontend: adk-web | kagent | librechat
  --dry-run           Render manifests to stdout without touching the cluster
  --teardown          Delete deployed frontend and session-router resources
  -h, --help          Show this help text

Set SKIP_ROUTER=true to deploy or remove only the frontend and leave the
session-router alone (the AX path deploys its own router, see deploy/ax/README.md).
EOF
}

NAMESPACE="${NAMESPACE:-llm-d-agent-substrate}"
ADK_NAMESPACE="${ADK_NAMESPACE:-${NAMESPACE}}"
KAGENT_NAMESPACE="${KAGENT_NAMESPACE:-kagent}"
KAGENT_VERSION="${KAGENT_VERSION:-0.10.7}"
FRONTEND="${FRONTEND:-}"
SKIP_ROUTER="${SKIP_ROUTER:-false}"

# Default upstream atespace and template (templates installed in agent-hermes-interactive: hermes, opencode).
# Override INTERACTIVE_ATESPACE / ACTOR_TEMPLATE for another harness or custom template.
INTERACTIVE_ATESPACE="${INTERACTIVE_ATESPACE:-agent-hermes-interactive}"
ACTOR_TEMPLATE="${ACTOR_TEMPLATE:-hermes}"
MODEL_NAME="${MODEL_NAME:-Qwen/Qwen3-32B}"
GUIDE_NAME="${GUIDE_NAME:-agent-substrate}"
APP_PART_OF="always-on-sandboxed-agent"
LIBRECHAT_CONFIG_MAP="librechat-config"

IMAGE_TAG="${IMAGE_TAG:-latest}"
LIBRECHAT_IMAGE="${LIBRECHAT_IMAGE:-ghcr.io/danny-avila/librechat:latest}"
MONGODB_IMAGE="${MONGODB_IMAGE:-mongo:7}"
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
        echo "ERROR: --frontend requires a value (adk-web|kagent|librechat)" >&2
        usage >&2
        exit 1
      fi
      FRONTEND="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "ERROR: unknown argument '$1'" >&2
      usage >&2
      exit 1
      ;;
  esac
done

require_frontend "${FRONTEND}" usage
normalize_image_registry

SESSION_ROUTER_IMAGE="${SESSION_ROUTER_IMAGE:-${IMAGE_REGISTRY}/session-router:${IMAGE_TAG}}"
ADK_WEB_IMAGE="${ADK_WEB_IMAGE:-${IMAGE_REGISTRY}/always-on-adk-web:${IMAGE_TAG}}"

export NAMESPACE ADK_NAMESPACE KAGENT_NAMESPACE APP_PART_OF LIBRECHAT_CONFIG_MAP
export SESSION_ROUTER_IMAGE LIBRECHAT_IMAGE MONGODB_IMAGE ADK_WEB_IMAGE
export LIBRECHAT_DOMAIN_CLIENT LIBRECHAT_DOMAIN_SERVER
export GATEWAY_ATE_API_ENDPOINT ATENET_ADDR
export INTERACTIVE_ATESPACE ACTOR_TEMPLATE MODEL_NAME GUIDE_NAME

VARS='${NAMESPACE} ${ADK_NAMESPACE} ${KAGENT_NAMESPACE} ${APP_PART_OF} ${LIBRECHAT_CONFIG_MAP} ${SESSION_ROUTER_IMAGE} ${LIBRECHAT_IMAGE} ${MONGODB_IMAGE} ${ADK_WEB_IMAGE} ${LIBRECHAT_DOMAIN_CLIENT} ${LIBRECHAT_DOMAIN_SERVER} ${GATEWAY_ATE_API_ENDPOINT} ${ATENET_ADDR} ${INTERACTIVE_ATESPACE} ${ACTOR_TEMPLATE} ${MODEL_NAME} ${GUIDE_NAME}'

render_kagent_bridge_configmap() {
  require_cmd python3
  python3 - "${KAGENT_NAMESPACE}" "${GUIDE_NAME}" "${DEMO_DIR}/frontends/kagent/a2a_bridge.py" <<'PY'
import pathlib
import sys

ns, guide, src_path = sys.argv[1], sys.argv[2], sys.argv[3]
src = pathlib.Path(src_path).read_text(encoding="utf-8")
indented = "\n".join(("    " + line) if line else "" for line in src.splitlines())
print(
    f"""apiVersion: v1
kind: ConfigMap
metadata:
  name: session-router-a2a-bridge
  namespace: {ns}
  labels:
    app.kubernetes.io/part-of: always-on-sandboxed-agent
    llm-d.ai/guide: {guide}
data:
  a2a_bridge.py: |
{indented}"""
)
PY
}

if [[ "${MODE}" == "dry-run" ]]; then
  if [[ "${SKIP_ROUTER}" != "true" ]]; then
    render_template "${SCRIPT_DIR}/session-router.yaml" "${VARS}"
    echo "---"
  fi
  case "${FRONTEND}" in
    adk-web)
      render_template "${DEMO_DIR}/frontends/adk-web/adk-web.yaml" "${VARS}"
      ;;
    kagent)
      render_template "${REPO_ROOT}/shared/frontends/kagent/values-base.yaml" "${VARS}"
      echo "---"
      render_template "${DEMO_DIR}/frontends/kagent/values.yaml" "${VARS}"
      echo "---"
      render_kagent_bridge_configmap
      echo "---"
      render_template "${DEMO_DIR}/frontends/kagent/kagent-agent.yaml" "${VARS}"
      ;;
    librechat)
      render_template "${DEMO_DIR}/frontends/librechat/librechat-config.yaml" "${VARS}"
      echo "---"
      render_template "${REPO_ROOT}/shared/frontends/librechat/base.yaml" "${VARS}"
      ;;
  esac
  exit 0
fi

require_cmd kubectl

if [[ "${MODE}" == "teardown" ]]; then
  case "${FRONTEND}" in
    adk-web)
      echo "==> Removing Google ADK Web from namespace ${ADK_NAMESPACE}..."
      render_template "${DEMO_DIR}/frontends/adk-web/adk-web.yaml" "${VARS}" | kubectl -n "${ADK_NAMESPACE}" delete --ignore-not-found=true -f -
      ;;
    kagent)
      echo "==> Removing kagent Agent CR and A2A bridge from namespace ${KAGENT_NAMESPACE}..."
      render_template "${DEMO_DIR}/frontends/kagent/kagent-agent.yaml" "${VARS}" | kubectl delete --ignore-not-found=true -f -
      render_kagent_bridge_configmap | kubectl delete --ignore-not-found=true -f -
      uninstall_kagent_helm --namespace "${KAGENT_NAMESPACE}"
      ;;
    librechat)
      echo "==> Removing LibreChat + MongoDB from namespace ${NAMESPACE}..."
      render_template "${REPO_ROOT}/shared/frontends/librechat/base.yaml" "${VARS}" | kubectl -n "${NAMESPACE}" delete --ignore-not-found=true -f -
      render_template "${DEMO_DIR}/frontends/librechat/librechat-config.yaml" "${VARS}" | kubectl -n "${NAMESPACE}" delete --ignore-not-found=true -f -
      ;;
  esac
  if [[ "${SKIP_ROUTER}" != "true" ]]; then
    echo "==> Removing shared session-router from namespace ${NAMESPACE}..."
    render_template "${SCRIPT_DIR}/session-router.yaml" "${VARS}" | kubectl -n "${NAMESPACE}" delete --ignore-not-found=true -f -
  fi
  exit 0
fi

if ! kubectl get namespace "${NAMESPACE}" >/dev/null 2>&1; then
  echo "ERROR: cannot access namespace '${NAMESPACE}'. Create it or check cluster credentials first." >&2
  exit 1
fi

if [[ "${FRONTEND}" == "kagent" ]]; then
  require_cmd helm
fi

if [[ "${SKIP_ROUTER}" == "true" ]]; then
  echo "==> SKIP_ROUTER=true: leaving the session-router in ${NAMESPACE} as it is."
else
  echo "==> Applying shared session-router to namespace ${NAMESPACE} (atespace=${INTERACTIVE_ATESPACE})..."
  render_template "${SCRIPT_DIR}/session-router.yaml" "${VARS}" | kubectl -n "${NAMESPACE}" apply -f -
  kubectl -n "${NAMESPACE}" rollout status deployment/session-router --timeout=180s
fi

case "${FRONTEND}" in
  adk-web)
    kubectl create namespace "${ADK_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
    echo "==> Applying Google ADK Web frontend to namespace ${ADK_NAMESPACE} (session-router in ${NAMESPACE})..."
    render_template "${DEMO_DIR}/frontends/adk-web/adk-web.yaml" "${VARS}" | kubectl -n "${ADK_NAMESPACE}" apply -f -
    kubectl -n "${ADK_NAMESPACE}" rollout status deployment/adk-web --timeout=300s
    echo "==> ADK Web ready. Expose locally with:"
    echo "    kubectl -n ${ADK_NAMESPACE} port-forward svc/adk-web 8083:8000"
    echo "    Open http://localhost:8083/dev-ui/"
    ;;
  kagent)
    TMP_VALUES_BASE="$(mktemp -t kagent-values-base-XXXXXX.yaml)"
    TMP_VALUES_DEMO="$(mktemp -t kagent-values-demo-XXXXXX.yaml)"
    trap 'rm -f "${TMP_VALUES_BASE}" "${TMP_VALUES_DEMO}"' EXIT
    render_template "${REPO_ROOT}/shared/frontends/kagent/values-base.yaml" "${VARS}" > "${TMP_VALUES_BASE}"
    render_template "${DEMO_DIR}/frontends/kagent/values.yaml" "${VARS}" > "${TMP_VALUES_DEMO}"
    install_kagent_helm \
      --namespace "${KAGENT_NAMESPACE}" \
      --version "${KAGENT_VERSION}" \
      -f "${TMP_VALUES_BASE}" \
      -f "${TMP_VALUES_DEMO}"
    echo "==> Applying kagent A2A bridge and Agent CR in ${KAGENT_NAMESPACE}..."
    render_kagent_bridge_configmap | kubectl apply -f -
    render_template "${DEMO_DIR}/frontends/kagent/kagent-agent.yaml" "${VARS}" | kubectl apply -f -
    kubectl -n "${KAGENT_NAMESPACE}" rollout status deployment/always-on-agent --timeout=180s
    echo "==> kagent ready. Expose locally with:"
    echo "    kubectl -n ${KAGENT_NAMESPACE} port-forward svc/kagent-ui 8082:8080"
    echo "    Open http://localhost:8082"
    ;;
  librechat)
    echo "==> Applying LibreChat + MongoDB frontend to namespace ${NAMESPACE}..."
    render_template "${DEMO_DIR}/frontends/librechat/librechat-config.yaml" "${VARS}" | kubectl -n "${NAMESPACE}" apply -f -
    render_template "${REPO_ROOT}/shared/frontends/librechat/base.yaml" "${VARS}" | kubectl -n "${NAMESPACE}" apply -f -

    echo "==> Waiting for LibreChat + MongoDB rollouts in ${NAMESPACE}..."
    kubectl -n "${NAMESPACE}" rollout status deployment/mongodb --timeout=180s
    kubectl -n "${NAMESPACE}" rollout status deployment/librechat --timeout=180s

    echo "==> Deployment complete. Expose LibreChat locally with:"
    echo "    kubectl -n ${NAMESPACE} port-forward svc/librechat 3080:3080"
    echo "    Open http://localhost:3080"
    ;;
esac
