# SPDX-License-Identifier: Apache-2.0
# ==============================================================================
# Cross-Plane Disaggregated Agent Optimization Demo (Topology 2, Part 2)
# Delta Overlay Verification, Live Deployment & Capacity Benchmark Makefile
# ==============================================================================

SHELL := /bin/bash
PYTHON ?= python3
FRONTEND ?= librechat
BASE_DIR ?= ../disaggregated-coding-agent
NAMESPACE ?= topo2-agent
ATESPACE ?= topo2-agent

export NAMESPACE ATESPACE

.PHONY: help verify deploy teardown benchmark charts

help: ## Show available commands for this demo
	@echo "=============================================================================="
	@echo "  Cross-Plane Disaggregated Agent Optimization Demo (Topology 2, Part 2)"
	@echo "=============================================================================="
	@echo ""
	@echo "Verification:"
	@echo "  make verify     Run Python compile, unittest, JSON/YAML dry-run & SPDX checks"
	@echo ""
	@echo "Live Cluster Deployment & Benchmarks (layers on $(BASE_DIR)):"
	@echo "  make deploy     Deploy base Part 1 stack (when present) + Part 2 O1-O4 overlay"
	@echo "  make benchmark  Run live fixed-capacity sweep (bench/run_live_gke_topo2_bench.py)"
	@echo "  make charts     Regenerate PNG charts from bench/results/live_gke_topo2_results.json"
	@echo "  make teardown   Remove Part 2 delta resources from NAMESPACE"
	@echo "=============================================================================="

verify: ## Run offline Python compile, unittest, delta dry-run, JSON & SPDX checks
	@$(PYTHON) -m py_compile \
	  bench/run_live_gke_topo2_bench.py \
	  bench/generate_charts.py \
	  bench/test_topo2_bench.py
	@$(PYTHON) -m unittest bench/test_topo2_bench.py
	@bash -n deploy/deploy.sh
	@./deploy/deploy.sh --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; assert len(docs) >= 11, f"expected >=11 delta K8s objects, got {len(docs)}"'
	@$(PYTHON) -c 'import json, pathlib; \
	  data=json.loads(pathlib.Path("bench/results/live_gke_topo2_results.json").read_text(encoding="utf-8")); \
	  assert len(data.get("cells", [])) == 12, "expected 12 benchmark cells"; \
	  print("OK: validated live_gke_topo2_results.json (12 cells).")'
	@$(PYTHON) -c 'import pathlib; root=pathlib.Path("."); \
	  exts={".py",".sh",".go"}; names={"Dockerfile","Makefile"}; \
	  files=[p for p in sorted(root.rglob("*")) if p.is_file() and (p.suffix in exts or p.name in names) and "__pycache__" not in p.parts]; \
	  missing=[str(p) for p in files if "SPDX-License-Identifier: Apache-2.0" not in p.read_text(encoding="utf-8", errors="ignore")[:400]]; \
	  assert not missing, f"Missing SPDX Apache-2.0 header: {missing}"; \
	  print(f"OK: {len(files)} source files passed unittest, delta dry-run, JSON, and SPDX Apache-2.0 checks.")'

deploy: ## Deploy base stack + Part 2 O1-O4 cross-plane overlay
	./deploy/deploy.sh --base-dir "$(BASE_DIR)" --frontend "$(FRONTEND)"

teardown: ## Tear down Part 2 delta resources
	./deploy/deploy.sh --base-dir "$(BASE_DIR)" --frontend "$(FRONTEND)" --teardown

benchmark: ## Run live fixed-capacity Topology 2 benchmark (requires live cluster)
	$(PYTHON) bench/run_live_gke_topo2_bench.py

charts: ## Regenerate charts from bench/results/live_gke_topo2_results.json
	$(PYTHON) bench/generate_charts.py
