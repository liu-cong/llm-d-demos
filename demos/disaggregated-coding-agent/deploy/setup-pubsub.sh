#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Idempotently provisions Cloud Pub/Sub topics, subscriptions, and Workload
# Identity IAM bindings for the Topology 2 llm-d-async inference plane.
set -euo pipefail

PROJECT_ID="${PROJECT_ID:-your-gcp-project-id}"
NAMESPACE="${NAMESPACE:-xplane-topo2}"
REQ_TOPIC="${REQ_TOPIC:-topo2-llm-requests}"
REQ_SUB="${REQ_SUB:-topo2-llm-requests-sub}"
RES_TOPIC="${RES_TOPIC:-topo2-llm-results}"
RES_SUB="${RES_SUB:-topo2-llm-results-sub}"
PUBSUB_SA_NAME="${PUBSUB_SA_NAME:-${GSA_NAME:-llm-d-topo2-pubsub}}"
GSA_EMAIL="${PUBSUB_GSA_EMAIL:-${PUBSUB_SA_NAME}@${PROJECT_ID}.iam.gserviceaccount.com}"

if [[ "${PROJECT_ID}" == "your-gcp-project-id" ]]; then
  echo "ERROR: set PROJECT_ID to your GCP project ID before running setup-pubsub.sh" >&2
  exit 1
fi

if ! command -v gcloud >/dev/null 2>&1; then
  echo "ERROR: required command 'gcloud' not found in PATH" >&2
  exit 1
fi

ensure_topic() {
  local topic="$1"
  if gcloud pubsub topics describe "${topic}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
    echo "    [ok] topic ${topic} already exists"
  else
    echo "    [create] topic ${topic}"
    gcloud pubsub topics create "${topic}" --project="${PROJECT_ID}"
  fi
}

ensure_subscription() {
  local sub="$1"
  local topic="$2"
  local ack_deadline="${3:-120}"
  if gcloud pubsub subscriptions describe "${sub}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
    echo "    [ok] subscription ${sub} already exists"
  else
    echo "    [create] subscription ${sub} -> ${topic} (ack-deadline=${ack_deadline}s)"
    gcloud pubsub subscriptions create "${sub}" \
      --project="${PROJECT_ID}" \
      --topic="${topic}" \
      --ack-deadline="${ack_deadline}" \
      --message-retention-duration=1h
  fi
}

echo "==> [1/3] Ensuring GCP Pub/Sub topics & subscriptions in ${PROJECT_ID}"
ensure_topic "${REQ_TOPIC}"
ensure_subscription "${REQ_SUB}" "${REQ_TOPIC}" 180
ensure_topic "${RES_TOPIC}"
ensure_subscription "${RES_SUB}" "${RES_TOPIC}" 60

echo "==> [2/3] Ensuring Workload Identity GCP Service Account ${GSA_EMAIL}"
if ! gcloud iam service-accounts describe "${GSA_EMAIL}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
  gcloud iam service-accounts create "${PUBSUB_SA_NAME}" \
    --project="${PROJECT_ID}" \
    --display-name="Topology 2 llm-d-async and infer-gateway Pub/Sub SA"
fi

for role in roles/pubsub.editor roles/monitoring.viewer; do
  gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
    --member="serviceAccount:${GSA_EMAIL}" \
    --role="${role}" \
    --condition=None \
    --quiet >/dev/null
done

echo "==> [3/3] Binding GKE Workload Identity (${PROJECT_ID}.svc.id.goog) for ${NAMESPACE}/{llm-d-async,infer-gateway}"
for ksa in llm-d-async infer-gateway; do
  gcloud iam service-accounts add-iam-policy-binding "${GSA_EMAIL}" \
    --project="${PROJECT_ID}" \
    --role="roles/iam.workloadIdentityUser" \
    --member="serviceAccount:${PROJECT_ID}.svc.id.goog[${NAMESPACE}/${ksa}]" \
    --quiet >/dev/null
done

echo "==> Pub/Sub and Workload Identity setup complete:"
echo "    REQ_TOPIC=${REQ_TOPIC} (${REQ_SUB})"
echo "    RES_TOPIC=${RES_TOPIC} (${RES_SUB})"
echo "    GSA_EMAIL=${GSA_EMAIL}"
