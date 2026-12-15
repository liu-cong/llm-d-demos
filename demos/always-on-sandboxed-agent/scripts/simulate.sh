#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Self-contained local simulator for Cloud-Hosted Always-On Sandboxed Agent (Part 1).
#
# Starts:
#   1. scripts/mock_sandbox_actor.py (:8087) - Python stdlib simulated agent sandbox
#   2. session-router/server.py      (:8090) - Headless OpenAI-compatible session router
#      running with LOCAL_DEMO_MODE=true and IdleSuspender enabled.
#
# Connect LibreChat (via librechat.yaml custom endpoint with X-Session-Id) or curl
# against http://127.0.0.1:${PORT}/v1.
set -euo pipefail

DEMO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PORT="${PORT:-8090}"
ACTOR_PORT="${ACTOR_PORT:-8087}"
IDLE_TIMEOUT_SECONDS="${IDLE_TIMEOUT_SECONDS:-60}"

if [[ $# -gt 0 ]]; then
  echo "ERROR: unknown argument '${1}' (no extra flags required)" >&2
  exit 1
fi

PYTHON_CMD=()
if python3 -c "import aiohttp" >/dev/null 2>&1; then
  PYTHON_CMD=(python3)
elif command -v uv >/dev/null 2>&1; then
  PYTHON_CMD=(uv run --with aiohttp python3)
elif [[ -x "${HOME}/.local/bin/uv" ]]; then
  PYTHON_CMD=("${HOME}/.local/bin/uv" run --with aiohttp python3)
else
  echo "ERROR: aiohttp is not installed in python3 and uv was not found." >&2
  echo "Install dependencies with: python3 -m pip install -r ${DEMO_DIR}/session-router/requirements.txt" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d -t always-on-agent-sim-XXXXXX)"
PIDS=()

cleanup() {
  local exit_code=$?
  trap - EXIT INT TERM
  for pid in "${PIDS[@]:-}"; do
    if [[ -n "${pid}" ]]; then
      pkill -TERM -P "${pid}" 2>/dev/null || true
      kill -TERM "${pid}" 2>/dev/null || true
    fi
  done
  wait 2>/dev/null || true
  rm -rf "${TMP_DIR}"
  exit "${exit_code}"
}
trap cleanup EXIT INT TERM

wait_for_http() {
  local name="$1"
  local url="$2"
  local log_file="$3"
  local tries="${4:-60}"
  local i
  for ((i = 1; i <= tries; i++)); do
    if curl -fsS -m 1 "${url}" >/dev/null 2>&1; then
      echo "    [ready] ${name} (${url})"
      return 0
    fi
    sleep 0.25
  done
  echo "ERROR: ${name} failed to become ready at ${url}" >&2
  [[ -f "${log_file}" ]] && cat "${log_file}" >&2
  return 1
}

echo "==> Starting simulated sandbox actor on 127.0.0.1:${ACTOR_PORT}..."
ACTOR_HOST="127.0.0.1" ACTOR_PORT="${ACTOR_PORT}" \
  python3 "${DEMO_DIR}/scripts/mock_sandbox_actor.py" >"${TMP_DIR}/actor.log" 2>&1 &
PIDS+=("$!")
wait_for_http "mock-sandbox-actor" "http://127.0.0.1:${ACTOR_PORT}/healthz" "${TMP_DIR}/actor.log"

echo "==> Starting session-router (LOCAL_DEMO_MODE=true) on 127.0.0.1:${PORT}..."
LOCAL_DEMO_MODE="true" \
HOST="127.0.0.1" \
PORT="${PORT}" \
LOCAL_ACTOR_URL="http://127.0.0.1:${ACTOR_PORT}" \
ACTOR_TEMPLATE="hermes-interactive" \
ACTOR_TEMPLATES="hermes-interactive,opencode-interactive" \
IDLE_TIMEOUT_SECONDS="${IDLE_TIMEOUT_SECONDS}" \
  "${PYTHON_CMD[@]}" "${DEMO_DIR}/session-router/server.py" >"${TMP_DIR}/session_router.log" 2>&1 &
PIDS+=("$!")
wait_for_http "session-router" "http://127.0.0.1:${PORT}/healthz" "${TMP_DIR}/session_router.log"

echo ""
echo "====================================================================="
echo "  Always-On Sandboxed Agent Local Simulator is LIVE (Simulated Mode)"
echo "  Status / Actors   : http://127.0.0.1:${PORT}/"
echo "  OpenAI API Base   : http://127.0.0.1:${PORT}/v1"
echo "  Try a streaming turn:"
echo "    curl -N http://127.0.0.1:${PORT}/v1/chat/completions \\"
echo "      -H 'Content-Type: application/json' \\"
echo "      -H 'X-Session-Id: demo-chat-1' \\"
echo "      -d '{\"model\":\"hermes-interactive\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"Check repo status\"}]}'"
echo "  Press Ctrl+C to stop cleanly."
echo "====================================================================="

wait
