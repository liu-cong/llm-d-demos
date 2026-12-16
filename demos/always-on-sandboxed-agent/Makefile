# SPDX-License-Identifier: Apache-2.0
# ==============================================================================
# Cloud-Hosted Always-On Sandboxed Agent Demo (Part 1)
# Live Kubernetes Deployment & Verification Makefile
# ==============================================================================

SHELL := /bin/bash
PYTHON ?= python3
FRONTEND ?= librechat

.PHONY: help verify deploy teardown

help: ## Show available commands for this demo
	@echo "=============================================================================="
	@echo "  Cloud-Hosted Always-On Sandboxed Agent Demo (llm-d)"
	@echo "=============================================================================="
	@echo ""
	@echo "Verification:"
	@echo "  make verify     Run offline syntax, manifest, license, and unit-test checks"
	@echo ""
	@echo "Live Cluster Deployment (Kubernetes + Agent Substrate + llm-d):"
	@echo "  make deploy     Render and apply stack (FRONTEND=librechat|kagent|adk-web)"
	@echo "  make teardown   Delete deployed workloads (FRONTEND=librechat|kagent|adk-web)"
	@echo "=============================================================================="

verify: ## Run offline syntax, manifest, license, and unit-test checks
	@$(PYTHON) -m py_compile \
	  session-router/server.py \
	  session-router/test_server.py \
	  frontends/adk-web/always_on_agent/__init__.py \
	  frontends/adk-web/always_on_agent/agent.py \
	  frontends/kagent/hermes_a2a_bridge.py
	@bash -n deploy/deploy.sh
	@./deploy/deploy.sh --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; assert len(docs) >= 5, f"expected >=5 K8s objects, got {len(docs)}"'
	@./deploy/deploy.sh --frontend adk-web --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; assert len(docs) == 3, f"expected 3 ADK K8s objects, got {len(docs)}"'
	@./deploy/deploy.sh --frontend kagent --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; assert len(docs) == 3, f"expected 3 kagent YAML docs, got {len(docs)}"'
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

deploy: ## Deploy stack (default FRONTEND=librechat; optional kagent or adk-web)
	./deploy/deploy.sh --frontend $(FRONTEND)

teardown: ## Tear down deployed workloads (default FRONTEND=librechat; optional kagent or adk-web)
	./deploy/deploy.sh --frontend $(FRONTEND) --teardown
