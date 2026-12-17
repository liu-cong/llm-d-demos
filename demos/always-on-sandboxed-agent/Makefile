# SPDX-License-Identifier: Apache-2.0
# ==============================================================================
# Cloud-Hosted Always-On Sandboxed Agent Demo (Part 1)
# Live Kubernetes Deployment & Verification Makefile
# ==============================================================================

SHELL := /bin/bash
PYTHON ?= python3
UV ?= $(shell command -v uv 2>/dev/null || ([ -x "$(HOME)/.local/bin/uv" ] && echo "$(HOME)/.local/bin/uv"))
INTERACTIVE_ATESPACE ?= agent-hermes-interactive
ACTOR_TEMPLATE ?= hermes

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
	@echo "  make deploy FRONTEND=adk-web|kagent|librechat     Render and apply stack"
	@echo "  make teardown FRONTEND=adk-web|kagent|librechat   Delete deployed workloads"
	@echo "  Defaults: INTERACTIVE_ATESPACE=$(INTERACTIVE_ATESPACE) ACTOR_TEMPLATE=$(ACTOR_TEMPLATE) (hermes | opencode)"
	@echo "=============================================================================="

verify: ## Run offline syntax, manifest, license, and unit-test checks
	@$(PYTHON) -m py_compile \
	  session-router/server.py \
	  session-router/test_server.py \
	  frontends/adk-web/always_on_agent/__init__.py \
	  frontends/adk-web/always_on_agent/agent.py \
	  frontends/kagent/a2a_bridge.py
	@bash -n deploy/deploy.sh
	@if FRONTEND= ./deploy/deploy.sh --dry-run >/dev/null 2>&1; then \
	  echo "ERROR: expected deploy/deploy.sh --dry-run without --frontend to fail fast" >&2; \
	  exit 1; \
	fi
	@./deploy/deploy.sh --frontend adk-web --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; names={(d.get("kind"), d.get("metadata",{}).get("name")) for d in docs}; assert len(docs) == 6, f"expected 6 K8s objects for adk-web, got {len(docs)}"; assert ("Deployment","session-router") in names and ("ServiceAccount","adk-web") in names and ("Deployment","adk-web") in names, f"missing expected adk-web objects: {names}"; assert not any("librechat" in (n or "") or "mongodb" in (n or "") for _, n in names), f"unexpected librechat/mongodb objects: {names}"'
	@./deploy/deploy.sh --frontend kagent --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; names={(d.get("kind"), d.get("metadata",{}).get("name")) for d in docs}; assert len(docs) == 7, f"expected 7 YAML docs for kagent, got {len(docs)}"; assert ("Deployment","session-router") in names and ("ConfigMap","session-router-a2a-bridge") in names and ("Agent","always-on-agent") in names, f"missing expected kagent objects: {names}"; assert not any("librechat" in (n or "") or "mongodb" in (n or "") for _, n in names), f"unexpected librechat/mongodb objects: {names}"'
	@./deploy/deploy.sh --frontend librechat --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; names={(d.get("kind"), d.get("metadata",{}).get("name")) for d in docs}; assert len(docs) == 9, f"expected 9 K8s objects for librechat, got {len(docs)}"; assert ("Deployment","session-router") in names and ("ConfigMap","librechat-config") in names and ("Deployment","librechat") in names and ("Deployment","mongodb") in names, f"unexpected librechat objects: {names}"'
	@$(PYTHON) -c 'import json, pathlib; data=json.loads(pathlib.Path("deploy/grafana-always-on-agent-dashboard.json").read_text(encoding="utf-8")); assert data.get("panels"), "dashboard missing panels"'
	@$(PYTHON) -c 'import pathlib; root=pathlib.Path("."); \
	  exts={".py",".sh"}; names={"Dockerfile","Makefile"}; \
	  files=[p for p in sorted(root.rglob("*")) if p.is_file() and (p.suffix in exts or p.name in names) and "__pycache__" not in p.parts]; \
	  missing=[str(p) for p in files if "SPDX-License-Identifier: Apache-2.0" not in p.read_text(encoding="utf-8", errors="ignore")[:400]]; \
	  assert not missing, f"Missing SPDX Apache-2.0 header: {missing}"; \
	  print(f"OK: {len(files)} source files passed syntax, manifest, and SPDX Apache-2.0 checks.")'
	@if $(PYTHON) -c "import aiohttp, pytest" >/dev/null 2>&1; then \
	  $(PYTHON) -m pytest -q session-router/test_server.py; \
	elif [ -n "$(UV)" ]; then \
	  $(UV) run --with-requirements session-router/requirements.txt pytest -q session-router/test_server.py; \
	else \
	  echo "ERROR: pytest and aiohttp are required for 'make verify' (install them in $(PYTHON) or install uv)." >&2; \
	  exit 1; \
	fi

deploy: ## Deploy stack (requires FRONTEND=adk-web|kagent|librechat)
	INTERACTIVE_ATESPACE="$(INTERACTIVE_ATESPACE)" ACTOR_TEMPLATE="$(ACTOR_TEMPLATE)" ./deploy/deploy.sh --frontend "$(FRONTEND)"

teardown: ## Tear down deployed workloads (requires FRONTEND=adk-web|kagent|librechat)
	INTERACTIVE_ATESPACE="$(INTERACTIVE_ATESPACE)" ACTOR_TEMPLATE="$(ACTOR_TEMPLATE)" ./deploy/deploy.sh --frontend "$(FRONTEND)" --teardown
