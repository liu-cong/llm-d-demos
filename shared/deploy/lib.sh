#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Shared shell helpers for Agent Substrate demos (`demos/*`).
# Intended to be sourced by demo deploy scripts (do not execute directly).

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  echo "ERROR: shared/deploy/lib.sh must be sourced, not executed directly." >&2
  exit 1
fi

# trim_ws <value>
# Prints <value> with leading and trailing ASCII whitespace removed.
trim_ws() {
  local s="$1"
  s="${s#"${s%%[![:space:]]*}"}"
  s="${s%"${s##*[![:space:]]}"}"
  printf '%s' "${s}"
}

# require_cmd <cmd>...
# Fails hard if any listed command is missing from PATH (or not executable when a path).
require_cmd() {
  local cmd
  for cmd in "$@"; do
    if [[ "${cmd}" == */* ]]; then
      if [[ ! -x "${cmd}" ]]; then
        echo "ERROR: required command '${cmd}' is not executable" >&2
        exit 1
      fi
    elif ! command -v "${cmd}" >/dev/null 2>&1; then
      echo "ERROR: required command '${cmd}' not found in PATH" >&2
      exit 1
    fi
  done
}

# normalize_image_registry [default_registry]
# Unifies IMAGE_REGISTRY and IMAGE_REPO (accepting either as an alias) and
# exports both. Falls back to [default_registry] (or placeholder registry)
# when both are unset/whitespace.
normalize_image_registry() {
  local default_reg="${1:-your-registry.example.com/your-project/llmd-demos}"
  local reg repo
  reg="$(trim_ws "${IMAGE_REGISTRY:-}")"
  repo="$(trim_ws "${IMAGE_REPO:-}")"

  if [[ -n "${reg}" && -n "${repo}" && "${reg}" != "${repo}" ]]; then
    echo "ERROR: IMAGE_REGISTRY ('${reg}') and IMAGE_REPO ('${repo}') are both set with conflicting values" >&2
    exit 1
  fi

  local resolved="${reg:-${repo:-${default_reg}}}"
  if [[ -z "${resolved}" ]]; then
    echo "ERROR: image registry must not be empty" >&2
    exit 1
  fi

  IMAGE_REGISTRY="${resolved}"
  IMAGE_REPO="${resolved}"
  export IMAGE_REGISTRY IMAGE_REPO
}

# require_frontend [frontend_value] [usage_fn]
# Enforces explicit FRONTEND selection in {adk-web, kagent, librechat} with zero
# default. Prints an error and optional usage_fn (defaults to `usage` if defined)
# then exits 1 when unset, whitespace, or unsupported.
require_frontend() {
  local value="${1:-${FRONTEND:-}}"
  local usage_fn="${2:-usage}"
  value="$(trim_ws "${value}")"

  if [[ -z "${value}" ]]; then
    echo "ERROR: FRONTEND is required (set --frontend <adk-web|kagent|librechat> or FRONTEND=<...>)" >&2
    if declare -F "${usage_fn}" >/dev/null 2>&1; then
      "${usage_fn}" >&2
    fi
    exit 1
  fi

  case "${value}" in
    adk-web|kagent|librechat)
      FRONTEND="${value}"
      export FRONTEND
      ;;
    *)
      echo "ERROR: unsupported FRONTEND '${value}' (supported: adk-web, kagent, librechat)" >&2
      if declare -F "${usage_fn}" >/dev/null 2>&1; then
        "${usage_fn}" >&2
      fi
      exit 1
      ;;
  esac
}

# render_template <src_file> [vars_list]
# Substitutes ${VAR} placeholders using envsubst (with Python fallback) and
# fails hard if any ${VAR} token remains unresolved after rendering.
render_template() {
  local src="${1:-}"
  local vars="${2:-}"
  if [[ -z "$(trim_ws "${src}")" || ! -f "${src}" ]]; then
    echo "ERROR: template file not found: '${src}'" >&2
    exit 1
  fi

  local rendered
  if command -v envsubst >/dev/null 2>&1; then
    if [[ -n "${vars}" ]]; then
      rendered="$(envsubst "${vars}" < "${src}")"
    else
      rendered="$(envsubst < "${src}")"
    fi
  else
    require_cmd python3
    rendered="$(python3 - "${src}" "${vars}" <<'PY'
import os
import re
import sys

src_path, vars_spec = sys.argv[1], sys.argv[2]
with open(src_path, encoding="utf-8") as fh:
    text = fh.read()

allowed = None
if vars_spec.strip():
    allowed = set(re.findall(r"[A-Za-z_][A-Za-z0-9_]*", vars_spec))

def replace(match: re.Match[str]) -> str:
    name = match.group(1)
    if allowed is not None and name not in allowed:
        return match.group(0)
    return os.environ.get(name, match.group(0))

sys.stdout.write(re.sub(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}", replace, text))
PY
)"
  fi

  if grep -qE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' <<< "${rendered}"; then
    echo "ERROR: unresolved template variable(s) in $(basename "${src}"):" >&2
    grep -nE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' <<< "${rendered}" >&2
    exit 1
  fi

  printf '%s\n' "${rendered}"
}

# install_kagent_helm [--namespace <ns>] [--version <ver>] [--kube-context <ctx>] [--timeout <dur>] [-f <values.yaml>]...
# Installs kagent CRDs (when absent) and the kagent Helm release using layered
# values files. Defaults namespace to KAGENT_NAMESPACE (or 'kagent'), version to
# KAGENT_VERSION (or '0.10.7'), and context to KUBE_CONTEXT.
install_kagent_helm() {
  local ns="${KAGENT_NAMESPACE:-kagent}"
  local version="${KAGENT_VERSION:-0.10.7}"
  local kube_ctx="${KUBE_CONTEXT:-}"
  local timeout="5m"
  local values_args=()

  while [[ $# -gt 0 ]]; do
    case "$1" in
      --namespace|-n)
        if [[ $# -lt 2 || -z "$(trim_ws "${2:-}")" ]]; then
          echo "ERROR: $1 requires a non-empty namespace" >&2
          exit 1
        fi
        ns="$2"
        shift 2
        ;;
      --version)
        if [[ $# -lt 2 || -z "$(trim_ws "${2:-}")" ]]; then
          echo "ERROR: --version requires a non-empty chart version" >&2
          exit 1
        fi
        version="$2"
        shift 2
        ;;
      --kube-context)
        kube_ctx="${2:-}"
        shift 2
        ;;
      --timeout)
        if [[ $# -lt 2 || -z "$(trim_ws "${2:-}")" ]]; then
          echo "ERROR: --timeout requires a duration" >&2
          exit 1
        fi
        timeout="$2"
        shift 2
        ;;
      -f|--values)
        if [[ $# -lt 2 || -z "$(trim_ws "${2:-}")" || ! -f "$2" ]]; then
          echo "ERROR: values file not found: '${2:-}'" >&2
          exit 1
        fi
        values_args+=(-f "$2")
        shift 2
        ;;
      *)
        echo "ERROR: install_kagent_helm: unknown argument '$1'" >&2
        exit 1
        ;;
    esac
  done

  require_cmd kubectl helm

  local kctl=(kubectl)
  local helm_ctx=()
  if [[ -n "$(trim_ws "${kube_ctx}")" ]]; then
    kctl+=(--context="${kube_ctx}")
    helm_ctx+=(--kube-context "${kube_ctx}")
  fi

  if ! "${kctl[@]}" get crd agents.kagent.dev >/dev/null 2>&1; then
    echo "==> Installing kagent-crds ${version} into ${ns}..."
    helm "${helm_ctx[@]}" upgrade --install kagent-crds \
      oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds \
      --version "${version}" \
      --namespace "${ns}" \
      --create-namespace
  else
    "${kctl[@]}" create namespace "${ns}" --dry-run=client -o yaml | "${kctl[@]}" apply -f -
  fi

  echo "==> Installing kagent ${version} into namespace ${ns}..."
  helm "${helm_ctx[@]}" upgrade --install kagent \
    oci://ghcr.io/kagent-dev/kagent/helm/kagent \
    --version "${version}" \
    --namespace "${ns}" \
    --create-namespace \
    "${values_args[@]}" \
    --wait --timeout "${timeout}"
}

# uninstall_kagent_helm [--namespace <ns>] [--kube-context <ctx>]
# Idempotently uninstalls the kagent Helm release from the target namespace.
uninstall_kagent_helm() {
  local ns="${KAGENT_NAMESPACE:-kagent}"
  local kube_ctx="${KUBE_CONTEXT:-}"

  while [[ $# -gt 0 ]]; do
    case "$1" in
      --namespace|-n)
        if [[ $# -lt 2 || -z "$(trim_ws "${2:-}")" ]]; then
          echo "ERROR: $1 requires a non-empty namespace" >&2
          exit 1
        fi
        ns="$2"
        shift 2
        ;;
      --kube-context)
        kube_ctx="${2:-}"
        shift 2
        ;;
      *)
        echo "ERROR: uninstall_kagent_helm: unknown argument '$1'" >&2
        exit 1
        ;;
    esac
  done

  if ! command -v helm >/dev/null 2>&1; then
    return 0
  fi

  local helm_args=(--namespace "${ns}")
  if [[ -n "$(trim_ws "${kube_ctx}")" ]]; then
    helm_args+=(--kube-context "${kube_ctx}")
  fi
  helm "${helm_args[@]}" uninstall kagent >/dev/null 2>&1 || true
}

# sync_tracelab_configmap <namespace> <dataset_file> [kubectl_cmd...]
# Gzips a local TraceLab JSONL dataset (or copies a .gz file), enforces the
# <= 700000 byte etcd ConfigMap limit, and applies ConfigMap/tracelab-replay-dataset.
# Fails hard when neither a non-empty local file nor an existing ConfigMap exists.
sync_tracelab_configmap() {
  if [[ $# -lt 2 ]]; then
    echo "ERROR: usage: sync_tracelab_configmap <namespace> <dataset_file> [kubectl_cmd...]" >&2
    exit 1
  fi
  local ns
  local dataset_file
  ns="$(trim_ws "$1")"
  dataset_file="$(trim_ws "$2")"
  shift 2

  if [[ -z "${ns}" ]]; then
    echo "ERROR: sync_tracelab_configmap: namespace must not be empty" >&2
    exit 1
  fi

  local kctl=("$@")
  if [[ ${#kctl[@]} -eq 0 ]]; then
    kctl=(kubectl)
  fi
  require_cmd "${kctl[0]}" gzip

  if [[ -n "${dataset_file}" && -f "${dataset_file}" ]]; then
    if [[ ! -s "${dataset_file}" ]]; then
      echo "ERROR: TraceLab dataset '${dataset_file}' is empty (0 bytes)" >&2
      exit 1
    fi
    local tmp_gz_dir gz_file gz_bytes
    tmp_gz_dir="$(mktemp -d)"
    gz_file="${tmp_gz_dir}/replay_sessions.jsonl.gz"

    if [[ "${dataset_file}" == *.gz ]]; then
      cp "${dataset_file}" "${gz_file}"
    else
      gzip -c -9 "${dataset_file}" > "${gz_file}"
    fi

    gz_bytes="$(wc -c < "${gz_file}" | tr -d '[:space:]')"
    if (( gz_bytes > 700000 )); then
      rm -rf "${tmp_gz_dir}"
      echo "ERROR: compressed TraceLab dataset (${gz_bytes} bytes) exceeds 700000 byte Kubernetes ConfigMap limit" >&2
      exit 1
    fi

    echo "==> Syncing ConfigMap tracelab-replay-dataset (${gz_bytes} bytes) from ${dataset_file}"
    if ! "${kctl[@]}" -n "${ns}" create configmap tracelab-replay-dataset \
      --from-file=replay_sessions.jsonl.gz="${gz_file}" \
      --dry-run=client -o yaml | "${kctl[@]}" apply -f -; then
      rm -rf "${tmp_gz_dir}"
      exit 1
    fi
    rm -rf "${tmp_gz_dir}"
    return 0
  fi

  if "${kctl[@]}" -n "${ns}" get configmap tracelab-replay-dataset >/dev/null 2>&1; then
    echo "==> Using existing ConfigMap tracelab-replay-dataset in ${ns}"
    return 0
  fi

  echo "ERROR: TraceLab dataset '${dataset_file}' not found locally and ConfigMap 'tracelab-replay-dataset' does not exist in '${ns}'." >&2
  echo "       Set TRACELAB_DATASET_FILE=/path/to/replay_sessions.jsonl (or pre-create the ConfigMap)." >&2
  exit 1
}
