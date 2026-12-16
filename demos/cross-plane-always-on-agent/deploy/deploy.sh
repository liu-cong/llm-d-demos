#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Idempotent Kubernetes deployment script for the Cross-Plane Always-On Agent
# delta overlay (Part 2):
#   - router-predictor-proxy (deploy/01-router-predictor.yaml)
#   - shared xplane CPO in Topology 1 mode (deploy/02-cpo.yaml)
#
# Reuses Part 1 (`../always-on-sandboxed-agent/`) for base manifests and frontends
# (LibreChat MIT default, plus optional kagent or Google ADK Web).
#
# Supports `--base-dir <path>`, `--frontend librechat|kagent|adk-web`,
# `--with-base`, `--overlay-only`, `--dry-run`, and `--teardown`.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEMO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

BASE_DIR="${BASE_DIR:-${DEMO_DIR}/../always-on-sandboxed-agent}"
BASE_DIR_EXPLICIT=0
FRONTEND="${FRONTEND:-librechat}"
WITH_BASE=0
OVERLAY_ONLY=0
MODE="apply"

NAMESPACE="${NAMESPACE:-llm-d-agent-substrate}"
INTERACTIVE_ATESPACE="${INTERACTIVE_ATESPACE:-agent-hermes-interactive}"
ACTOR_TEMPLATE="${ACTOR_TEMPLATE:-hermes-interactive}"
MODEL_NAME="${MODEL_NAME:-Qwen/Qwen3-32B}"
GUIDE_NAME="${GUIDE_NAME:-agent-substrate}"

IMAGE_REPO="${IMAGE_REPO:-${IMAGE_REGISTRY:-your-registry.example.com/your-project/llmd-demos}}"
IMAGE_TAG="${IMAGE_TAG:-latest}"
ROUTER_PREDICTOR_IMAGE="${ROUTER_PREDICTOR_IMAGE:-${IMAGE_REPO}/router-predictor-proxy:${IMAGE_TAG}}"
XPLANE_IMAGE="${XPLANE_IMAGE:-${CPO_IMAGE:-${IMAGE_REPO}/xplane:v0.1.0}}"

# Standardize on upstream guides/agent-substrate/router service DNS (:80 works out of the box for Plane A;
# Plane B KV hints on SESSION_CONTROL_URL :9002 require the experimental SessionControlAPI endpoint).
UPSTREAM_LLMD_URL="${UPSTREAM_LLMD_URL:-http://agent-substrate-epp.${NAMESPACE}.svc.cluster.local:80}"
SESSION_CONTROL_URL="${SESSION_CONTROL_URL:-http://agent-substrate-epp.${NAMESPACE}.svc.cluster.local:9002}"
CPO_ACTOR_BACKEND="${CPO_ACTOR_BACKEND:-ateapi-http}"
ATE_API_ENDPOINT="${ATE_API_ENDPOINT:-https://api.ate-system.svc:443}"
ATENET_ADDR="${ATENET_ADDR:-atenet-router.ate-system.svc:443}"
WAKE_URL_TEMPLATE="${WAKE_URL_TEMPLATE:-https://${ATENET_ADDR}/actors/%s/ready}"
TRACELAB_DATASET_FILE="${TRACELAB_DATASET_FILE:-${DEMO_DIR}/data/replay_sessions.jsonl}"

usage() {
  cat <<'EOF'
Usage: deploy.sh [options]

Deploy or preview the Part 2 cross-plane overlay (router-predictor-proxy + xplane CPO)
layered on top of Part 1 (../always-on-sandboxed-agent/).

Options:
  --base-dir <path>                 Path to Part 1 demo (default: ../always-on-sandboxed-agent)
  --frontend <librechat|kagent|adk-web>
                                    Frontend passed to Part 1 base deploy (default: librechat)
  --with-base                       Include Part 1 base manifests in --dry-run or --teardown
  --overlay-only                    In apply mode, skip Part 1 deploy (requires Part 1 running)
  --dry-run                         Render Kubernetes manifests to stdout without cluster access
  --teardown                        Delete Part 2 cross-plane resources from NAMESPACE
  -h, --help                        Show this help message
EOF
}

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
    --with-base)
      WITH_BASE=1
      shift
      ;;
    --overlay-only)
      OVERLAY_ONLY=1
      shift
      ;;
    --base-dir)
      if [[ $# -lt 2 || -z "${2:-}" ]]; then
        echo "ERROR: --base-dir requires a non-empty path" >&2
        exit 1
      fi
      BASE_DIR="$2"
      BASE_DIR_EXPLICIT=1
      shift 2
      ;;
    --frontend)
      if [[ $# -lt 2 || -z "${2:-}" ]]; then
        echo "ERROR: --frontend requires a value (librechat|kagent|adk-web)" >&2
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
      echo "ERROR: unknown argument '$1' (run with --help for usage)" >&2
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

if (( WITH_BASE == 1 && OVERLAY_ONLY == 1 )); then
  echo "ERROR: --with-base and --overlay-only are mutually exclusive" >&2
  exit 1
fi

require_base_deploy() {
  if [[ ! -x "${BASE_DIR}/deploy/deploy.sh" ]]; then
    echo "ERROR: Part 1 base deploy script not found at '${BASE_DIR}/deploy/deploy.sh'." >&2
    echo "       Ensure demos/always-on-sandboxed-agent/ is checked out, pass --base-dir <path>," >&2
    echo "       or deploy Part 1 first and pass --overlay-only." >&2
    exit 1
  fi
}

if (( BASE_DIR_EXPLICIT == 1 || WITH_BASE == 1 )); then
  require_base_deploy
fi

export NAMESPACE INTERACTIVE_ATESPACE ACTOR_TEMPLATE MODEL_NAME GUIDE_NAME
export IMAGE_REPO IMAGE_TAG
export ROUTER_PREDICTOR_IMAGE XPLANE_IMAGE
export UPSTREAM_LLMD_URL SESSION_CONTROL_URL WAKE_URL_TEMPLATE
export CPO_ACTOR_BACKEND ATE_API_ENDPOINT ATENET_ADDR

VARS='${ROUTER_PREDICTOR_IMAGE} ${XPLANE_IMAGE} ${UPSTREAM_LLMD_URL} ${SESSION_CONTROL_URL} ${WAKE_URL_TEMPLATE} ${CPO_ACTOR_BACKEND} ${ATE_API_ENDPOINT} ${INTERACTIVE_ATESPACE}'

MANIFESTS=(
  "${SCRIPT_DIR}/01-router-predictor.yaml"
  "${SCRIPT_DIR}/02-cpo.yaml"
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
  if (( WITH_BASE == 1 )); then
    "${BASE_DIR}/deploy/deploy.sh" --frontend "${FRONTEND}" --dry-run
  fi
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
  echo "==> Removing Part 2 cross-plane workloads from namespace ${NAMESPACE}..."
  for manifest in "${MANIFESTS[@]}"; do
    render_manifest "${manifest}" | kubectl -n "${NAMESPACE}" delete --ignore-not-found=true -f -
  done
  kubectl -n "${NAMESPACE}" delete configmap tracelab-replay-dataset --ignore-not-found=true
  if (( WITH_BASE == 1 )); then
    echo "==> Removing Part 1 base workloads from ${BASE_DIR}..."
    "${BASE_DIR}/deploy/deploy.sh" --frontend "${FRONTEND}" --teardown
  fi
  exit 0
fi

if ! kubectl get namespace "${NAMESPACE}" >/dev/null 2>&1; then
  echo "ERROR: cannot access namespace '${NAMESPACE}'. Create it or verify cluster auth first." >&2
  exit 1
fi

if (( OVERLAY_ONLY == 1 )); then
  if ! kubectl -n "${NAMESPACE}" get svc session-router >/dev/null 2>&1; then
    echo "ERROR: Part 1 prerequisite svc/session-router not found in namespace '${NAMESPACE}'." >&2
    echo "       Deploy Part 1 (${BASE_DIR}) first, or omit --overlay-only." >&2
    exit 1
  fi
else
  require_base_deploy
  echo "==> Deploying Part 1 base stack from ${BASE_DIR} (frontend=${FRONTEND})..."
  "${BASE_DIR}/deploy/deploy.sh" --frontend "${FRONTEND}"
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
elif ! kubectl -n "${NAMESPACE}" get configmap tracelab-replay-dataset >/dev/null 2>&1; then
  echo "ERROR: ${TRACELAB_DATASET_FILE} not found locally and ConfigMap 'tracelab-replay-dataset' does not exist in '${NAMESPACE}'." >&2
  echo "       Set TRACELAB_DATASET_FILE=/path/to/replay_sessions.jsonl (or pre-create the ConfigMap)." >&2
  exit 1
fi

for manifest in "${MANIFESTS[@]}"; do
  echo "==> Applying $(basename "${manifest}")"
  render_manifest "${manifest}" | kubectl -n "${NAMESPACE}" apply -f -
done

echo "==> Waiting for Part 2 cross-plane rollouts in ${NAMESPACE}..."
kubectl -n "${NAMESPACE}" rollout status deployment/router-predictor-proxy --timeout=120s
kubectl -n "${NAMESPACE}" rollout status deployment/cpo --timeout=120s

echo "==> Cross-plane overlay deployed in ${NAMESPACE}:"
echo "    xplane CPO:            svc/cpo:8085 (data), svc/cpo:9090 (admin)"
echo "    router-predictor-proxy: svc/router-predictor-proxy:8086"
echo "    Grafana dashboard:     deploy/observability/grafana-cross-plane-dashboard.json"
