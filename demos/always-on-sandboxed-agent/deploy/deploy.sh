#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Idempotent Kubernetes deployment script for LibreChat (MIT) + MongoDB + headless session-router.
# Supports `--dry-run` (offline manifest rendering & check) and `--teardown`.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

NAMESPACE="${NAMESPACE:-llm-d-agent-substrate}"
INTERACTIVE_ATESPACE="${INTERACTIVE_ATESPACE:-agent-hermes-interactive}"
ACTOR_TEMPLATE="${ACTOR_TEMPLATE:-hermes-interactive}"
MODEL_NAME="${MODEL_NAME:-Qwen/Qwen3-32B}"
GUIDE_NAME="${GUIDE_NAME:-agent-substrate}"

IMAGE_REPO="${IMAGE_REPO:-your-registry.example.com/your-project/llmd-demos}"
IMAGE_TAG="${IMAGE_TAG:-latest}"
SESSION_ROUTER_IMAGE="${SESSION_ROUTER_IMAGE:-${IMAGE_REPO}/session-router:${IMAGE_TAG}}"
LIBRECHAT_IMAGE="${LIBRECHAT_IMAGE:-ghcr.io/danny-avila/librechat:latest}"
MONGODB_IMAGE="${MONGODB_IMAGE:-mongo:7}"
LIBRECHAT_DOMAIN_CLIENT="${LIBRECHAT_DOMAIN_CLIENT:-http://localhost:3080}"
LIBRECHAT_DOMAIN_SERVER="${LIBRECHAT_DOMAIN_SERVER:-http://localhost:3080}"

GATEWAY_ATE_API_ENDPOINT="${GATEWAY_ATE_API_ENDPOINT:-api.ate-system.svc:443}"
ATENET_ADDR="${ATENET_ADDR:-atenet-router.ate-system.svc:443}"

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

export SESSION_ROUTER_IMAGE LIBRECHAT_IMAGE MONGODB_IMAGE
export LIBRECHAT_DOMAIN_CLIENT LIBRECHAT_DOMAIN_SERVER
export GATEWAY_ATE_API_ENDPOINT ATENET_ADDR
export INTERACTIVE_ATESPACE ACTOR_TEMPLATE MODEL_NAME GUIDE_NAME

VARS='${SESSION_ROUTER_IMAGE} ${LIBRECHAT_IMAGE} ${MONGODB_IMAGE} ${LIBRECHAT_DOMAIN_CLIENT} ${LIBRECHAT_DOMAIN_SERVER} ${GATEWAY_ATE_API_ENDPOINT} ${ATENET_ADDR} ${INTERACTIVE_ATESPACE} ${ACTOR_TEMPLATE} ${MODEL_NAME} ${GUIDE_NAME}'
MANIFEST="${SCRIPT_DIR}/librechat-and-session-router.yaml"

render_manifest() {
  local rendered
  if command -v envsubst >/dev/null 2>&1; then
    rendered="$(envsubst "${VARS}" < "${MANIFEST}")"
  else
    rendered="$(python3 -c '
import os, re, sys
text = open(sys.argv[1], encoding="utf-8").read()
print(re.sub(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}", lambda m: os.environ.get(m.group(1), m.group(0)), text))
' "${MANIFEST}")"
  fi
  if grep -qE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' <<< "${rendered}"; then
    echo "ERROR: unresolved template variable(s) in $(basename "${MANIFEST}"):" >&2
    grep -nE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' <<< "${rendered}" >&2
    exit 1
  fi
  printf '%s\n' "${rendered}"
}

if [[ "${MODE}" == "dry-run" ]]; then
  render_manifest
  exit 0
fi

if ! command -v kubectl >/dev/null 2>&1; then
  echo "ERROR: required command 'kubectl' not found in PATH" >&2
  exit 1
fi

if [[ "${MODE}" == "teardown" ]]; then
  echo "==> Removing LibreChat, MongoDB, and session-router from namespace ${NAMESPACE}..."
  render_manifest | kubectl -n "${NAMESPACE}" delete --ignore-not-found=true -f -
  exit 0
fi

if ! kubectl get namespace "${NAMESPACE}" >/dev/null 2>&1; then
  echo "ERROR: cannot access namespace '${NAMESPACE}'. Create it or check cluster credentials first." >&2
  exit 1
fi

echo "==> Applying LibreChat + MongoDB + session-router to namespace ${NAMESPACE} (atespace=${INTERACTIVE_ATESPACE})..."
render_manifest | kubectl -n "${NAMESPACE}" apply -f -

echo "==> Waiting for rollouts in ${NAMESPACE}..."
kubectl -n "${NAMESPACE}" rollout status deployment/mongodb --timeout=180s
kubectl -n "${NAMESPACE}" rollout status deployment/session-router --timeout=180s
kubectl -n "${NAMESPACE}" rollout status deployment/librechat --timeout=180s

echo "==> Deployment complete. Expose LibreChat locally with:"
echo "    kubectl -n ${NAMESPACE} port-forward svc/librechat 3080:3080"
echo "    Open http://localhost:3080"
