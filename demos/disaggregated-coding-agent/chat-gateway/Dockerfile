# SPDX-License-Identifier: Apache-2.0
# Multi-stage build for topo2-chat-gateway (OpenAI-compatible + A2A Topology 2
# External Brain loop over infer-gateway & tool-executor + kubectl-ate actor auto-provisioning).
#
# Build from demos/disaggregated-coding-agent/:
#   docker build -f chat-gateway/Dockerfile \
#     --build-arg ATE_TOOLS_IMAGE="${IMAGE_REGISTRY}/ate-tools:${IMAGE_TAG}" \
#     -t "${IMAGE_REGISTRY}/topo2-chat-gateway:${IMAGE_TAG}" .
ARG ATE_TOOLS_IMAGE=ghcr.io/agent-substrate/substrate/ate-tools:latest
FROM golang:1.23-alpine AS builder

WORKDIR /src
COPY go.mod ./
COPY chat-gateway ./chat-gateway

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
    -o /out/topo2-chat-gateway \
    ./chat-gateway

FROM ${ATE_TOOLS_IMAGE} AS ate-tools

FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 10001 nonroot \
    && useradd -u 10001 -g 10001 -M -s /sbin/nologin nonroot

COPY --from=builder /out/topo2-chat-gateway /usr/local/bin/topo2-chat-gateway
COPY --from=ate-tools /usr/local/bin/kubectl-ate /usr/local/bin/kubectl-ate

USER 10001:10001

ENV CHAT_GATEWAY_ADDR=:8080 \
    INFER_URL=http://infer-gateway.topo2-agent.svc.cluster.local:8080 \
    TOOL_URL=http://tool-executor.topo2-agent.svc.cluster.local:8080 \
    ATE_API_ENDPOINT=api.ate-system.svc:443 \
    ATE_TOKEN_FILE=/var/run/ate/token \
    KUBECTL_ATE_BIN=/usr/local/bin/kubectl-ate \
    ATESPACE=topo2-agent \
    ACTOR_TEMPLATE=topo2-exec-actor \
    SELF_CALLBACK_URL=http://topo2-chat-gateway.topo2-agent.svc.cluster.local:8080 \
    PUBLIC_URL=http://topo2-chat-gateway.topo2-agent.svc:8080 \
    UPSTREAM_MODEL=Qwen/Qwen3-32B

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/topo2-chat-gateway"]
