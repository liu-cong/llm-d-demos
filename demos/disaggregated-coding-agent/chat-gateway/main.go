// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	var (
		addr           = flag.String("addr", envOrDefault("CHAT_GATEWAY_ADDR", ":8080"), "HTTP listen address")
		inferURL       = flag.String("infer-url", envOrDefault("INFER_URL", "http://infer-gateway.topo2-agent.svc.cluster.local:8080"), "Inference gateway base URL")
		toolURL        = flag.String("tool-url", envOrDefault("TOOL_URL", "http://tool-executor.topo2-agent.svc.cluster.local:8080"), "Tool executor base URL")
		ateAPIEndpoint = flag.String("ate-api-endpoint", envOrDefault("ATE_API_ENDPOINT", "api.ate-system.svc:443"), "Agent Substrate ATE API endpoint")
		ateTokenFile   = flag.String("ate-token-file", envOrDefault("ATE_TOKEN_FILE", "/var/run/ate/token"), "Projected ATE ServiceAccount token path")
		kubectlATEBin  = flag.String("kubectl-ate-bin", envOrDefault("KUBECTL_ATE_BIN", "/usr/local/bin/kubectl-ate"), "Path to kubectl-ate binary")
		atespace       = flag.String("atespace", envOrDefault("ATESPACE", "topo2-agent"), "Agent Substrate atespace")
		actorTemplate  = flag.String("actor-template", envOrDefault("ACTOR_TEMPLATE", "topo2-exec-actor"), "Agent Substrate ActorTemplate name")
		selfURL        = flag.String("self-url", envOrDefault("SELF_CALLBACK_URL", "http://topo2-chat-gateway.topo2-agent.svc.cluster.local:8080"), "In-cluster callback base URL for infer-gateway and tool-executor")
		publicURL      = flag.String("public-url", envOrDefault("PUBLIC_URL", "http://topo2-chat-gateway.topo2-agent.svc:8080"), "Advertised A2A AgentCard URL")
		upstreamModel  = flag.String("upstream-model", envOrDefault("UPSTREAM_MODEL", "Qwen/Qwen3-32B"), "Upstream vLLM model ID")
		maxTurns       = flag.Int("max-turns", envIntOrDefault("MAX_TOOL_TURNS", 6), "Maximum tool-call turns per chat completion")
		turnTimeout    = flag.Duration("turn-timeout", envDurationOrDefault("TURN_TIMEOUT", 120*time.Second), "Per-turn inference or tool callback timeout")
	)
	flag.Parse()

	srv, err := NewServer(Config{
		InferURL:       *inferURL,
		ToolURL:        *toolURL,
		ATEAPIEndpoint: *ateAPIEndpoint,
		ATETokenFile:   *ateTokenFile,
		KubectlATEBin:  *kubectlATEBin,
		Atespace:       *atespace,
		ActorTemplate:  *actorTemplate,
		SelfURL:        *selfURL,
		PublicURL:      *publicURL,
		UpstreamModel:  *upstreamModel,
		MaxTurns:       *maxTurns,
		TurnTimeout:    *turnTimeout,
	})
	if err != nil {
		log.Fatalf("topo2-chat-gateway init failed: %v", err)
	}
	defer srv.Close()

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("topo2-chat-gateway listening on %s (infer=%s tool=%s atespace=%s template=%s self=%s)",
			*addr, *inferURL, *toolURL, *atespace, *actorTemplate, *selfURL)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		log.Fatalf("topo2-chat-gateway server error: %v", err)
	case sig := <-sigCh:
		log.Printf("topo2-chat-gateway received %s, shutting down", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envIntOrDefault(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			return parsed
		}
	}
	return def
}

func envDurationOrDefault(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if parsed, err := time.ParseDuration(v); err == nil && parsed > 0 {
			return parsed
		}
	}
	return def
}
