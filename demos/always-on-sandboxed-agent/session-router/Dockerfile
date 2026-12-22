# SPDX-License-Identifier: Apache-2.0
FROM python:3.13-slim

ARG TARGETARCH=amd64
ARG KUBECTL_VERSION=v1.32.2
ARG SUBSTRATE_VERSION=v1.0.0
# AX release whose `ax` CLI is baked in for CONTROLLER=ax.
ARG AX_VERSION=v0.4.0

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*

# Install kubectl and verify its SHA-256 checksum.
RUN set -eux; \
    curl -fsSL -o /usr/local/bin/kubectl \
      "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH}/kubectl"; \
    curl -fsSL -o /tmp/kubectl.sha256 \
      "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH}/kubectl.sha256"; \
    echo "$(cat /tmp/kubectl.sha256)  /usr/local/bin/kubectl" | sha256sum -c -; \
    chmod 0755 /usr/local/bin/kubectl; \
    rm -f /tmp/kubectl.sha256

# Install kubectl-ate plugin from agent-substrate/substrate release and verify SHA-256.
RUN set -eux; \
    ASSET="kubectl-ate-linux-${TARGETARCH}"; \
    BASE_URL="https://github.com/agent-substrate/substrate/releases/download/${SUBSTRATE_VERSION}"; \
    curl -fsSL -o /usr/local/bin/kubectl-ate "${BASE_URL}/${ASSET}"; \
    curl -fsSL -o /tmp/kubectl-ate.sha256 "${BASE_URL}/${ASSET}.sha256"; \
    EXPECTED="$(awk '{print $1}' /tmp/kubectl-ate.sha256)"; \
    echo "${EXPECTED}  /usr/local/bin/kubectl-ate" | sha256sum -c -; \
    chmod 0755 /usr/local/bin/kubectl-ate; \
    rm -f /tmp/kubectl-ate.sha256

# Install the `ax` CLI from the AX release tarball and verify it against checksums.txt.
RUN set -eux; \
    ASSET="ax_linux_${TARGETARCH}.tar.gz"; \
    BASE_URL="https://github.com/google/ax/releases/download/${AX_VERSION}"; \
    mkdir /tmp/ax-release; \
    cd /tmp/ax-release; \
    curl -fsSL -o "${ASSET}" "${BASE_URL}/${ASSET}"; \
    curl -fsSL -o checksums.txt "${BASE_URL}/checksums.txt"; \
    awk -v asset="${ASSET}" '$2 == asset' checksums.txt > ax.sha256; \
    if [ "$(wc -l < ax.sha256)" -ne 1 ]; then \
      echo "checksums.txt of AX ${AX_VERSION} has no single entry for ${ASSET}" >&2; \
      exit 1; \
    fi; \
    sha256sum -c ax.sha256; \
    tar -xzf "${ASSET}" ax; \
    install -m 0755 ax /usr/local/bin/ax; \
    cd /; \
    rm -rf /tmp/ax-release; \
    ax version

WORKDIR /app

COPY requirements.txt /app/requirements.txt
RUN pip install --no-cache-dir -r /app/requirements.txt

COPY server.py substrate_controller.py ax_controller.py test_server.py /app/

RUN useradd --uid 10001 --create-home --shell /usr/sbin/nologin router \
    && chown -R 10001:10001 /app

ENV PORT=8090 \
    PYTHONUNBUFFERED=1

USER 10001
EXPOSE 8090

ENTRYPOINT ["python3", "/app/server.py"]
