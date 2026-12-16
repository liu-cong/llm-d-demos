# SPDX-License-Identifier: Apache-2.0
# ==============================================================================
# Disaggregated Coding Agent Demo (Topology 2, Part 1)
# Live Kubernetes Deployment & Verification Makefile
# ==============================================================================

SHELL := /bin/bash
PYTHON ?= python3
FRONTEND ?= librechat

.PHONY: help verify deploy teardown

help: ## Show available commands for this demo
	@echo "=============================================================================="
	@echo "  Disaggregated Coding Agent Demo (Topology 2, llm-d)"
	@echo "=============================================================================="
	@echo ""
	@echo "Verification:"
	@echo "  make verify     Run Go race tests, Python compile/unittest, dry-run & SPDX checks"
	@echo ""
	@echo "Live Cluster Deployment (Kubernetes + Agent Substrate + llm-d-async + xplane):"
	@echo "  make deploy     Deploy stack (FRONTEND=librechat|adk-web|kagent)"
	@echo "  make teardown   Delete deployed workloads (FRONTEND=librechat|adk-web|kagent)"
	@echo "=============================================================================="

verify: ## Run offline Go race tests, Python checks, dry-run manifests, and SPDX checks
	@go test -race -count=1 ./...
	@$(PYTHON) -m py_compile \
	  local-harness/mcp_bridge.py \
	  local-harness/local_agent_cli.py \
	  local-harness/test_local_harness.py \
	  frontends/adk-web/topo2_agent/__init__.py \
	  frontends/adk-web/topo2_agent/agent.py
	@$(PYTHON) -m unittest local-harness/test_local_harness.py
	@bash -n deploy/deploy.sh deploy/setup-pubsub.sh local-harness/run_local_harness_e2e.sh
	@./deploy/deploy.sh --frontend librechat --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; assert len(docs) >= 13, f"expected >=13 K8s objects for librechat, got {len(docs)}"'
	@./deploy/deploy.sh --frontend adk-web --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; assert len(docs) >= 10, f"expected >=10 K8s objects for adk-web, got {len(docs)}"'
	@./deploy/deploy.sh --frontend kagent --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; assert len(docs) >= 15, f"expected >=15 YAML docs for kagent, got {len(docs)}"'
	@$(PYTHON) -c 'import pathlib; root=pathlib.Path("."); \
	  exts={".py",".sh",".go"}; names={"Dockerfile","Makefile"}; \
	  files=[p for p in sorted(root.rglob("*")) if p.is_file() and (p.suffix in exts or p.name in names) and "__pycache__" not in p.parts]; \
	  missing=[str(p) for p in files if "SPDX-License-Identifier: Apache-2.0" not in p.read_text(encoding="utf-8", errors="ignore")[:400]]; \
	  assert not missing, f"Missing SPDX Apache-2.0 header: {missing}"; \
	  print(f"OK: {len(files)} source files passed Go race tests, unittest, dry-run, and SPDX Apache-2.0 checks.")'

deploy: ## Deploy stack (default FRONTEND=librechat; optional adk-web or kagent)
	./deploy/deploy.sh --frontend $(FRONTEND)

teardown: ## Tear down deployed workloads (default FRONTEND=librechat; optional adk-web or kagent)
	./deploy/deploy.sh --frontend $(FRONTEND) --teardown
