#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Live Stage 1 E2E runner: Local Native CLI -> Remote Cloud Sandbox.
# Opens kubectl port-forwards to infer-gateway (:8080), topo2-chat-gateway
# (:8080), and tool-executor (:8080) in namespace ${KUBE_NAMESPACE:-topo2-agent},
# executes a multi-turn coding session via local_agent_cli.py + mcp_bridge.py,
# and saves the terminal transcript & metrics delta to ${OUTPUT_FILE}.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KUBE_CONTEXT="${KUBE_CONTEXT:-}"
NAMESPACE="${KUBE_NAMESPACE:-${NAMESPACE:-topo2-agent}}"
ATESPACE="${ATESPACE:-${NAMESPACE}}"
OUTPUT_FILE="${OUTPUT_FILE:-${SCRIPT_DIR}/live_e2e_output.txt}"
SESSION_ID="${TOPO2_SESSION_ID:-local-cli-v1-$(date -u +%Y%m%d%H%M%S)}"
INFER_PORT="${INFER_PORT:-18080}"
GATEWAY_PORT="${GATEWAY_PORT:-18081}"
TOOL_EXECUTOR_PORT="${TOOL_EXECUTOR_PORT:-18082}"

KCTL=(kubectl)
if [[ -n "${KUBE_CONTEXT}" ]]; then
  KCTL+=(--context="${KUBE_CONTEXT}")
fi

PF_INFER_PID=""
PF_GATEWAY_PID=""
PF_TOOL_PID=""

cleanup() {
  for pid in "${PF_INFER_PID}" "${PF_GATEWAY_PID}" "${PF_TOOL_PID}"; do
    if [[ -n "${pid}" ]]; then
      kill "${pid}" 2>/dev/null || true
      wait "${pid}" 2>/dev/null || true
    fi
  done
}
trap cleanup EXIT

wait_for_http() {
  local url="$1"
  local label="$2"
  for _ in $(seq 1 40); do
    if curl -fsS "${url}" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.5
  done
  echo "ERROR: timed out waiting for ${label} at ${url}" >&2
  return 1
}

echo "Starting kubectl port-forwards (namespace: ${NAMESPACE})..."
"${KCTL[@]}" -n "${NAMESPACE}" \
  port-forward --address 127.0.0.1 svc/infer-gateway "${INFER_PORT}:8080" >/tmp/pf-infer-gateway.log 2>&1 &
PF_INFER_PID=$!

"${KCTL[@]}" -n "${NAMESPACE}" \
  port-forward --address 127.0.0.1 svc/topo2-chat-gateway "${GATEWAY_PORT}:8080" >/tmp/pf-gateway.log 2>&1 &
PF_GATEWAY_PID=$!

"${KCTL[@]}" -n "${NAMESPACE}" \
  port-forward --address 127.0.0.1 svc/tool-executor "${TOOL_EXECUTOR_PORT}:8080" >/tmp/pf-tool-executor.log 2>&1 &
PF_TOOL_PID=$!

wait_for_http "http://127.0.0.1:${INFER_PORT}/readyz" "infer-gateway (:${INFER_PORT})"
wait_for_http "http://127.0.0.1:${GATEWAY_PORT}/healthz" "topo2-chat-gateway (:${GATEWAY_PORT})"
wait_for_http "http://127.0.0.1:${TOOL_EXECUTOR_PORT}/readyz" "tool-executor (:${TOOL_EXECUTOR_PORT})"

echo "Port-forwards ready. Running live Stage 1 local harness E2E (session=${SESSION_ID})..."
python3 -u "${SCRIPT_DIR}/local_agent_cli.py" \
  --infer-url "http://127.0.0.1:${INFER_PORT}" \
  --tool-gateway-url "http://127.0.0.1:${GATEWAY_PORT}" \
  --tool-executor-url "http://127.0.0.1:${TOOL_EXECUTOR_PORT}" \
  --atespace "${ATESPACE}" \
  --session-id "${SESSION_ID}" \
  2>&1 | tee "${OUTPUT_FILE}"

echo ""
echo "Saved live Stage 1 E2E output to ${OUTPUT_FILE}"
