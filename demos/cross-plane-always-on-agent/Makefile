# SPDX-License-Identifier: Apache-2.0
# ==============================================================================
# Cross-Plane Always-On Agent Optimization Demo (Part 2)
# Local Simulator, Verification, Live Deployment & Benchmark Makefile
# ==============================================================================

SHELL := /bin/bash
PYTHON ?= python3
PORT ?= 8086

.PHONY: help simulate verify deploy teardown benchmark

help: ## Show available commands for this demo
	@echo "=============================================================================="
	@echo "  Cross-Plane Always-On Agent Optimization Demo (llm-d)"
	@echo "=============================================================================="
	@echo ""
	@echo "Quick Local Simulator (No Cluster Required):"
	@echo "  make simulate   Start TraceLab predictor proxy simulator on :$(PORT)"
	@echo "                  (set XPLANE_BIN=/path/to/xplane for full CPO + mock_actor loop)"
	@echo "  make verify     Run Go race tests, Python compile, manifest, JSON & SPDX checks"
	@echo ""
	@echo "Live Cluster Deployment & Capacity Benchmarks:"
	@echo "  make deploy     Render and apply router-predictor-proxy, xplane CPO, and Open WebUI"
	@echo "  make benchmark  Run live fixed-capacity sweep (bench/run_live_gke_capacity_bench.py)"
	@echo "  make teardown   Delete cross-plane demo workloads from NAMESPACE"
	@echo "=============================================================================="

simulate: ## Launch local simulator on :$(PORT) (no cluster required)
	PORT=$(PORT) ./scripts/simulate.sh

verify: ## Run offline Go tests, Python compile, manifest, JSON, and SPDX checks
	@cd router-plugin && go test -race -count=1 ./...
	@$(PYTHON) -m py_compile \
	  actor-shim/cpo_retry_hook.py \
	  actor-shim/mock_actor.py \
	  actor-shim/test_cpo_retry_hook.py \
	  bench/run_live_gke_capacity_bench.py \
	  bench/run_tracelab_ablation.py \
	  bench/cpo_e2e_bench.py \
	  bench/generate_charts.py \
	  bench/generate_live_gke_charts.py \
	  bench/test_ablation.py
	@bash -n scripts/simulate.sh deploy/deploy.sh
	@./deploy/deploy.sh --dry-run | $(PYTHON) -c 'import sys, yaml; docs=[d for d in yaml.safe_load_all(sys.stdin) if d]; assert len(docs) >= 10, f"expected >=10 K8s objects, got {len(docs)}"'
	@$(PYTHON) -c 'import json, pathlib; \
	  targets=[pathlib.Path("deploy/observability/grafana-cross-plane-dashboard.json"), *sorted(pathlib.Path("bench/results").glob("*.json"))]; \
	  [json.loads(p.read_text(encoding="utf-8")) for p in targets]; \
	  print(f"OK: validated {len(targets)} JSON files.")'
	@$(PYTHON) -c 'import pathlib; root=pathlib.Path("."); \
	  exts={".py",".sh",".go"}; names={"Dockerfile","Makefile"}; \
	  files=[p for p in sorted(root.rglob("*")) if p.is_file() and (p.suffix in exts or p.name in names) and "__pycache__" not in p.parts]; \
	  missing=[str(p) for p in files if "SPDX-License-Identifier: Apache-2.0" not in p.read_text(encoding="utf-8", errors="ignore")[:400]]; \
	  assert not missing, f"Missing SPDX Apache-2.0 header: {missing}"; \
	  print(f"OK: {len(files)} source files passed Go race tests, syntax, manifest, and SPDX Apache-2.0 checks.")'
	@if $(PYTHON) -c "import aiohttp, httpx, pytest" >/dev/null 2>&1; then \
	  $(PYTHON) -m pytest -q actor-shim/test_cpo_retry_hook.py; \
	else \
	  echo "INFO: aiohttp/httpx/pytest not installed in $(PYTHON); skipping Python async pytest suite (run with 'uv run --with aiohttp --with httpx --with pytest pytest actor-shim/test_cpo_retry_hook.py')."; \
	fi

deploy: ## Deploy cross-plane stack (router-predictor-proxy + xplane CPO + Open WebUI)
	./deploy/deploy.sh

teardown: ## Remove cross-plane demo workloads from NAMESPACE
	./deploy/deploy.sh --teardown

benchmark: ## Run live fixed-capacity concurrent-session benchmark (requires live cluster)
	$(PYTHON) bench/run_live_gke_capacity_bench.py
