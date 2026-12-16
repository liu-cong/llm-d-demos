# SPDX-License-Identifier: Apache-2.0
# Multi-stage build for the Topology 2 async tool-executor service.
#
# Build from demos/disaggregated-coding-agent/:
#   docker build -f tool-executor/Dockerfile \
#     -t "${IMAGE_REGISTRY}/topo2-tool-executor:${IMAGE_TAG}" .
FROM golang:1.23-alpine AS builder

WORKDIR /src
COPY go.mod ./
COPY pkg ./pkg
COPY tool-executor ./tool-executor

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
    -o /out/tool-executor \
    ./tool-executor

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/tool-executor /usr/local/bin/tool-executor

USER 10001:10001

ENV TOOL_EXECUTOR_ADDR=:8080 \
    ATESPACE=xplane-topo2 \
    ATENET_URL=https://atenet-router.ate-system.svc:443 \
    ROUTER_CERT_DIR=/run/router-client \
    STATELESS_POOL_URL="" \
    ATE_BRIDGE_URL=http://xplane.xplane-topo2.svc.cluster.local:8089 \
    ATE_TOKEN_FILE=/var/run/ate/token

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/tool-executor"]
