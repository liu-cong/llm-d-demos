# SPDX-License-Identifier: Apache-2.0
# google/adk-web (Apache-2.0) running always_on_agent backed by session-router.
#
# Build from demos/always-on-sandboxed-agent/:
#   docker build -f frontends/adk-web/Dockerfile \
#     -t "${IMAGE_REGISTRY}/always-on-adk-web:${IMAGE_TAG}" frontends/adk-web
FROM python:3.12-slim

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 10001 nonroot \
    && useradd -u 10001 -g 10001 -m -s /sbin/nologin nonroot

RUN pip install --no-cache-dir \
    "google-adk==2.16.1" \
    httpx

WORKDIR /app
COPY always_on_agent /app/agents/always_on_agent
RUN chown -R 10001:10001 /app

USER 10001:10001

ENV SESSION_ROUTER_URL=http://session-router:8090/v1/chat/completions \
    ACTOR_MODEL=interactive-agent \
    ROUTER_TIMEOUT_SECONDS=300 \
    PYTHONUNBUFFERED=1

EXPOSE 8000

CMD ["adk", "web", "--host", "0.0.0.0", "--port", "8000", "--no-reload", "--no_use_local_storage", "/app/agents"]
