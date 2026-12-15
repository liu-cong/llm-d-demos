# SPDX-License-Identifier: Apache-2.0
# ==============================================================================
# Cloud-Hosted Always-On Sandboxed Agent Demo (Part 1)
# Local Simulator & Live Kubernetes Deployment Makefile
# ==============================================================================

SHELL := /bin/bash
PYTHON ?= python3
PORT ?= 8090

.PHONY: help simulate verify deploy teardown

help: ## Show available commands for this demo
	@echo "=============================================================================="
	@echo "  Cloud-Hosted Always-On Sandboxed Agent Demo (llm-d)"
	@echo "=============================================================================="
	@echo ""
	@echo "Quick Local Simulator (No Cluster Required):"
	@echo "  make simulate   Start mock sandbox actor + headless session-router on :$(PORT)"
	@echo "  make verify     Run offline syntax, manifest, license, and unit-test checks"
	@echo ""
	@echo "Live Cluster Deployment (Kubernetes + Agent Substrate + llm-d):"
	@echo "  make deploy     Render and apply LibreChat + MongoDB + session-router manifests"
	@echo "  make teardown   Delete LibreChat + MongoDB + session-router workloads from NAMESPACE"
	@echo "=============================================================================="

simulate: ## Launch the local simulator (no cluster required)
	PORT=$(PORT) ./scripts/simulate.sh

verify: ## Run offline syntax, manifest, license, and unit-test checks
	@$(PYTHON) -m py_compile session-router/server.py session-router/test_server.py scripts/mock_sandbox_actor.py
	@bash -n scripts/simulate.sh deploy/deploy.sh
	@./deploy/deploy.sh --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; assert len(docs) >= 5, f"expected >=5 K8s objects, got {len(docs)}"'
	@$(PYTHON) -c 'import json, pathlib; data=json.loads(pathlib.Path("deploy/grafana-always-on-agent-dashboard.json").read_text(encoding="utf-8")); assert data.get("panels"), "dashboard missing panels"'
	@$(PYTHON) -c 'import pathlib; root=pathlib.Path("."); \
	  exts={".py",".sh"}; names={"Dockerfile","Makefile"}; \
	  files=[p for p in sorted(root.rglob("*")) if p.is_file() and (p.suffix in exts or p.name in names) and "__pycache__" not in p.parts]; \
	  missing=[str(p) for p in files if "SPDX-License-Identifier: Apache-2.0" not in p.read_text(encoding="utf-8", errors="ignore")[:400]]; \
	  assert not missing, f"Missing SPDX Apache-2.0 header: {missing}"; \
	  print(f"OK: {len(files)} source files passed syntax, manifest, and SPDX Apache-2.0 checks.")'
	@if $(PYTHON) -c "import aiohttp, pytest" >/dev/null 2>&1; then \
	  $(PYTHON) -m pytest -q session-router/test_server.py; \
	else \
	  echo "INFO: aiohttp/pytest not installed in $(PYTHON); skipping async pytest suite (run with 'uv run --with aiohttp --with pytest pytest session-router/test_server.py')."; \
	fi

deploy: ## Deploy LibreChat + MongoDB + headless session-router to a live cluster
	./deploy/deploy.sh

teardown: ## Tear down LibreChat + MongoDB + headless session-router from the target namespace
	./deploy/deploy.sh --teardown
