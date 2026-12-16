# SPDX-License-Identifier: Apache-2.0
# google/adk-web (Apache-2.0) running topo2_agent backed by llm-d
# and Agent Substrate gVisor sandbox tool execution via tool-executor.
#
# Build from demos/disaggregated-coding-agent/:
#   docker build -f frontends/adk-web/Dockerfile \
#     --build-arg ATE_TOOLS_IMAGE="${IMAGE_REGISTRY}/ate-tools:${IMAGE_TAG}" \
#     -t "${IMAGE_REGISTRY}/topo2-adk-web:${IMAGE_TAG}" frontends/adk-web
ARG ATE_TOOLS_IMAGE=ghcr.io/agent-substrate/substrate/ate-tools:latest
FROM ${ATE_TOOLS_IMAGE} AS ate-tools

FROM python:3.12-slim

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 10001 nonroot \
    && useradd -u 10001 -g 10001 -m -s /sbin/nologin nonroot

RUN pip install --no-cache-dir \
    google-adk \
    litellm \
    httpx

COPY --from=ate-tools /usr/local/bin/kubectl-ate /usr/local/bin/kubectl-ate

WORKDIR /app
COPY topo2_agent /app/agents/topo2_agent
RUN chown -R 10001:10001 /app

USER 10001:10001

ENV TOOL_EXECUTOR_URL=http://tool-executor.topo2-agent.svc.cluster.local:8080 \
    LLM_API_BASE=http://agent-substrate-epp.llm-d-agent-substrate.svc:80/v1 \
    LLM_MODEL=openai/Qwen/Qwen3-32B \
    LLM_API_KEY=dummy \
    ATESPACE=topo2-agent \
    ACTOR_TEMPLATE=topo2-exec-actor \
    ATE_API_ENDPOINT=api.ate-system.svc:443 \
    ATE_TOKEN_FILE=/var/run/ate/token \
    KUBECTL_ATE_BIN=/usr/local/bin/kubectl-ate \
    ADK_CALLBACK_PORT=18080 \
    ADK_CALLBACK_BASE_URL=http://topo2-adk-web.topo2-agent.svc.cluster.local:18080 \
    PYTHONUNBUFFERED=1

EXPOSE 8000 18080

CMD ["adk", "web", "--host", "0.0.0.0", "--port", "8000", "/app/agents"]
