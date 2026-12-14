#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Self-contained local simulator for Cross-Plane Always-On Agent Optimization (Part 2).
#
# Starts the Go TraceLab-calibrated `router-predictor-proxy` in mock-backend mode
# on :${PORT:-8086} using either a user-supplied TraceLab JSONL dataset (`DATASET_PATH`)
# or a generated synthetic multi-provider TraceLab sample fixture.
#
# Optionally, when `XPLANE_BIN` points to a built `github.com/liu-cong/xplane`
# binary, also launches `actor-shim/mock_actor.py` (:8087/:8088) and `xplane`
# (:8085 data / :9090 admin) for the full cross-plane suspend + replay loop.
set -euo pipefail

DEMO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PORT="${PORT:-8086}"
CPO_PORT="${CPO_PORT:-8085}"
CPO_ADMIN_PORT="${CPO_ADMIN_PORT:-9090}"
ACTOR_PORT="${ACTOR_PORT:-8087}"
ACTOR_READY_PORT="${ACTOR_READY_PORT:-8088}"
ATESPACE="${ATESPACE:-local-demo}"
SUSPEND_THRESHOLD_MS="${SUSPEND_THRESHOLD_MS:-500}"
KV_OFFLOAD_THRESHOLD_MS="${KV_OFFLOAD_THRESHOLD_MS:-1500}"
PREWARM_LEAD_MS="${PREWARM_LEAD_MS:-400}"
DATASET_PATH="${DATASET_PATH:-}"
XPLANE_BIN="${XPLANE_BIN:-}"

if ! command -v go >/dev/null 2>&1; then
  echo "ERROR: go toolchain (1.22+) not found in PATH" >&2
  exit 1
fi

DEMO_TMP_DIR="$(mktemp -d -t cross-plane-sim-XXXXXX)"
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
  rm -rf "${DEMO_TMP_DIR}"
  exit "${exit_code}"
}
trap cleanup EXIT INT TERM

wait_for_http() {
  local name="$1"
  local url="$2"
  local log_file="$3"
  local tries="${4:-80}"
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

if [[ -z "${DATASET_PATH}" ]]; then
  DATASET_PATH="${DEMO_TMP_DIR}/sample_tracelab.jsonl"
  echo "==> Generating synthetic TraceLab sample fixture at ${DATASET_PATH} (set DATASET_PATH for full corpus)..."
  python3 - "${DATASET_PATH}" <<'PY'
import json, sys
out_path = sys.argv[1]
tools = [("Bash", 2200), ("exec_command", 1700), ("shell_command", 1600), ("write_stdin", 850), ("apply_patch", 420), ("Edit", 260), ("Read", 120)]
in_lvls = [12000, 24000, 48000, 96000, 140000]
app_lvls = [600, 2200, 6500, 15000]
out_lvls = [25, 100, 220, 450, 900, 2000]
rpk = 1
with open(out_path, "w", encoding="utf-8") as fh:
    for i in range(40):
        rounds = []
        for r in range(8):
            in_t = in_lvls[(i + r) % len(in_lvls)]
            app_t = min(app_lvls[(i * 3 + r) % len(app_lvls)], in_t // 2)
            tname, tbase = tools[(i + r) % len(tools)]
            lat = tbase + ((i * 17 + r * 31) % 240)
            rounds.append({
                "round_pk": rpk,
                "round_index": r,
                "input_tokens_total": in_t,
                "prefix_tokens": in_t - app_t,
                "newly_append_tokens": app_t,
                "output_tokens": out_lvls[(i + r) % len(out_lvls)],
                "round_tool_wall_span_ms": lat,
                "tool_calls": [{"tool_name": tname, "tool_wall_latency_ms": lat}],
            })
            rpk += 1
        fh.write(json.dumps({
            "session_id": f"sim-{1000 + i}",
            "provider": "codex" if i < 14 else "claude",
            "model": "Qwen/Qwen3-32B",
            "num_rounds": len(rounds),
            "total_tool_calls": len(rounds),
            "rounds": rounds,
        }) + "\n")
PY
elif [[ ! -f "${DATASET_PATH}" ]]; then
  echo "ERROR: DATASET_PATH does not exist: ${DATASET_PATH}" >&2
  exit 1
fi

echo "==> Building router-predictor-proxy..."
(
  cd "${DEMO_DIR}/router-plugin"
  go build -o "${DEMO_TMP_DIR}/router-predictor-proxy" ./cmd/router-predictor-proxy
)

echo "==> Starting router-predictor-proxy (simulated mock backend) on 127.0.0.1:${PORT}..."
PORT="${PORT}" \
DATASET_PATH="${DATASET_PATH}" \
MOCK_BACKEND="true" \
SUSPEND_THRESHOLD_MS="${SUSPEND_THRESHOLD_MS}" \
KV_OFFLOAD_THRESHOLD_MS="${KV_OFFLOAD_THRESHOLD_MS}" \
  "${DEMO_TMP_DIR}/router-predictor-proxy" >"${DEMO_TMP_DIR}/router.log" 2>&1 &
PIDS+=("$!")
wait_for_http "router-predictor-proxy" "http://127.0.0.1:${PORT}/healthz" "${DEMO_TMP_DIR}/router.log"

if [[ -n "${XPLANE_BIN}" && -x "${XPLANE_BIN}" ]]; then
  PYTHON_CMD=()
  if python3 -c "import aiohttp, httpx" >/dev/null 2>&1; then
    PYTHON_CMD=(python3)
  elif command -v uv >/dev/null 2>&1; then
    PYTHON_CMD=(uv run --with aiohttp --with httpx python3)
  elif [[ -x "${HOME}/.local/bin/uv" ]]; then
    PYTHON_CMD=("${HOME}/.local/bin/uv" run --with aiohttp --with httpx python3)
  fi

  if [[ "${#PYTHON_CMD[@]}" -gt 0 ]]; then
    echo "==> Starting mock_actor.py on :${ACTOR_PORT} (ready :${ACTOR_READY_PORT})..."
    CPO_URL="http://127.0.0.1:${CPO_PORT}" \
    API_SERVER_PORT="${ACTOR_PORT}" \
    READY_PORT="${ACTOR_READY_PORT}" \
    MOCK_TOOL_LATENCY_SCALE="${MOCK_TOOL_LATENCY_SCALE:-0.4}" \
      "${PYTHON_CMD[@]}" "${DEMO_DIR}/actor-shim/mock_actor.py" >"${DEMO_TMP_DIR}/mock_actor.log" 2>&1 &
    PIDS+=("$!")
    wait_for_http "mock-actor" "http://127.0.0.1:${ACTOR_READY_PORT}/ready" "${DEMO_TMP_DIR}/mock_actor.log"

    echo "==> Starting xplane (Topology 1) on data :${CPO_PORT}, admin :${CPO_ADMIN_PORT}..."
    "${XPLANE_BIN}" \
      --addr="127.0.0.1:${CPO_PORT}" \
      --admin-addr="127.0.0.1:${CPO_ADMIN_PORT}" \
      --infer-mode=direct-sync \
      --infer-url="http://127.0.0.1:${PORT}" \
      --router-plugin-url="http://127.0.0.1:${PORT}" \
      --actor-backend=ateapi-http \
      --ate-endpoint="http://127.0.0.1:${ACTOR_PORT}" \
      --kv-backend=session-control \
      --session-control-url="http://127.0.0.1:${PORT}" \
      --atespace="${ATESPACE}" \
      --in-actor-replay=true \
      --prewarm-mode=open-loop-timer \
      --prewarm-lead-ms="${PREWARM_LEAD_MS}" \
      --suspend-threshold-ms="${SUSPEND_THRESHOLD_MS}" \
      --kv-offload-threshold-ms="${KV_OFFLOAD_THRESHOLD_MS}" \
      --replay-max-entries=4096 \
      --replay-ttl=10m \
      --shutdown-grace=5s >"${DEMO_TMP_DIR}/xplane.log" 2>&1 &
    PIDS+=("$!")
    wait_for_http "xplane" "http://127.0.0.1:${CPO_ADMIN_PORT}/readyz" "${DEMO_TMP_DIR}/xplane.log"
  fi
fi

echo ""
echo "====================================================================="
echo "  Cross-Plane Always-On Agent Local Simulator is LIVE (Simulated)"
echo "  Status / Endpoints : http://127.0.0.1:${PORT}/"
echo "  Predictor Stats    : http://127.0.0.1:${PORT}/v1/predictor/stats"
echo "  Try Plane A + Plane B advisory headers:"
echo "    curl -i -X POST http://127.0.0.1:${PORT}/v1/predict/llm \\"
echo "      -H 'Content-Type: application/json' \\"
echo "      -d '{\"input_tokens\":60000,\"prefix_tokens\":58000,\"append_tokens\":2000,\"est_output_tokens\":350,\"queue_depth\":1}'"
echo "    curl -i -X POST http://127.0.0.1:${PORT}/v1/predict/tool \\"
echo "      -H 'Content-Type: application/json' \\"
echo "      -d '{\"tool_names\":[\"Read\",\"Bash\"]}'"
echo "  Press Ctrl+C to stop cleanly."
echo "====================================================================="

wait
