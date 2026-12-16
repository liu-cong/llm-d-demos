// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	modelGVisor = "topo2-qwen3-32b-gvisor"
	modelAsync  = "topo2-qwen3-32b-async"

	defaultMaxBodyBytes = 4 << 20
	defaultMaxTurns     = 6
	defaultTurnTimeout  = 120 * time.Second
	maxStoredTasks      = 256

	headerAgentSessionID = "X-Agent-Session-Id"
	headerSessionID      = "X-Session-Id"
	headerOpenWebUIChat  = "X-OpenWebUI-Chat-Id"
	headerTargetActor    = "Ate-Target-Actor"
	headerActorRole      = "X-Actor-Role"

	defaultSystemPrompt = "You are a Topology 2 Autonomous Coding Agent running on Kubernetes with a dedicated gVisor sandbox actor and a stateless tool pool. " +
		"When the user asks to run shell commands, inspect or edit workspace files, or look up technical docs, call the appropriate tool immediately. " +
		"After receiving tool outputs, present the exact results clearly and concisely."
)

var (
	thinkBlockRE = regexp.MustCompile(`(?s)<think>.*?</think>\s*`)
	validNameRE  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	defaultTools = buildDefaultTools()
)

// ActorEnsurer ensures an Agent Substrate actor exists before routing tools to it.
type ActorEnsurer interface {
	EnsureActor(ctx context.Context, atespace, template, actorName string) error
}

// Config configures the Topology 2 Chat & A2A Gateway.
type Config struct {
	XPlaneURL      string
	ATEBridgeURL   string
	ATEAPIEndpoint string
	ATETokenFile   string
	KubectlATEBin  string
	Atespace       string
	ActorTemplate  string
	SelfURL        string
	PublicURL      string
	UpstreamModel  string
	MaxTurns       int
	TurnTimeout    time.Duration
	MaxBodyBytes   int64
	HTTPClient     *http.Client
	ActorEnsurer   ActorEnsurer
}

// Server bridges OpenAI-compatible chat frontends (LibreChat, Open WebUI) and
// A2A clients (kagent) into the real Topology 2 xplane async External Brain loop.
type Server struct {
	xplaneURL     string
	ateBridgeURL  string
	atespace      string
	actorTemplate string
	selfURL       string
	publicURL     string
	upstreamModel string
	maxTurns      int
	turnTimeout   time.Duration
	maxBodyBytes  int64
	httpClient    *http.Client
	ensurer       ActorEnsurer

	ctx    context.Context
	cancel context.CancelFunc

	waiterMu     sync.Mutex
	inferWaiters map[string]chan decodedInferResult
	toolWaiters  map[string]chan toolExecResult

	actorMu     sync.Mutex
	knownActors map[string]bool
	actorLocks  map[string]*sync.Mutex

	taskMu    sync.Mutex
	tasks     map[string]*a2aTask
	taskOrder []string

	requestsTotal  atomic.Int64
	toolCallsTotal atomic.Int64
	actorsCreated  atomic.Int64
	errorsTotal    atomic.Int64
}

type kubectlATEEnsurer struct {
	bin       string
	endpoint  string
	tokenFile string
	timeout   time.Duration
}

func (k *kubectlATEEnsurer) EnsureActor(ctx context.Context, atespace, template, actorName string) error {
	if strings.TrimSpace(k.bin) == "" {
		return errors.New("kubectl-ate binary path is not configured")
	}
	cmdCtx, cancel := context.WithTimeout(ctx, k.timeout)
	defer cancel()

	args := []string{}
	if strings.TrimSpace(k.endpoint) != "" {
		args = append(args, "--endpoint", k.endpoint)
	}
	if strings.TrimSpace(k.tokenFile) != "" {
		if _, err := os.Stat(k.tokenFile); err == nil {
			args = append(args, "--token-file", k.tokenFile)
		}
	}
	args = append(args, "create", "actor", "-a", atespace, "--template", template, actorName)

	cmd := exec.CommandContext(cmdCtx, k.bin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(msg), "already exists") {
			return nil
		}
		return fmt.Errorf("kubectl-ate create actor %s/%s failed: %w (%s)", atespace, actorName, err, msg)
	}
	return nil
}

// NewServer validates cfg and constructs a Server.
func NewServer(cfg Config) (*Server, error) {
	xplaneURL := strings.TrimRight(strings.TrimSpace(cfg.XPlaneURL), "/")
	if err := validateHTTPURL(xplaneURL); err != nil {
		return nil, fmt.Errorf("chat-gateway: xplane-url: %w", err)
	}
	selfURL := strings.TrimRight(strings.TrimSpace(cfg.SelfURL), "/")
	if err := validateHTTPURL(selfURL); err != nil {
		return nil, fmt.Errorf("chat-gateway: self-url: %w", err)
	}
	publicURL := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	if publicURL == "" {
		publicURL = selfURL
	}
	if err := validateHTTPURL(publicURL); err != nil {
		return nil, fmt.Errorf("chat-gateway: public-url: %w", err)
	}
	ateBridgeURL := strings.TrimRight(strings.TrimSpace(cfg.ATEBridgeURL), "/")
	if ateBridgeURL != "" {
		if err := validateHTTPURL(ateBridgeURL); err != nil {
			return nil, fmt.Errorf("chat-gateway: ate-bridge-url: %w", err)
		}
	}

	atespace := strings.TrimSpace(cfg.Atespace)
	if atespace == "" {
		atespace = "xplane-topo2"
	}
	if !validNameRE.MatchString(atespace) {
		return nil, fmt.Errorf("chat-gateway: invalid atespace %q", atespace)
	}
	template := strings.TrimSpace(cfg.ActorTemplate)
	if template == "" {
		template = "topo2-exec-actor"
	}
	if !validNameRE.MatchString(template) {
		return nil, fmt.Errorf("chat-gateway: invalid actor-template %q", template)
	}

	upstreamModel := strings.TrimSpace(cfg.UpstreamModel)
	if upstreamModel == "" {
		upstreamModel = "Qwen/Qwen3-32B"
	}
	maxTurns := cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMaxTurns
	}
	turnTimeout := cfg.TurnTimeout
	if turnTimeout <= 0 {
		turnTimeout = defaultTurnTimeout
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxBodyBytes
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        128,
				MaxIdleConnsPerHost: 64,
				IdleConnTimeout:     90 * time.Second,
			},
		}
	}

	ensurer := cfg.ActorEnsurer
	if ensurer == nil {
		ensurer = &kubectlATEEnsurer{
			bin:       strings.TrimSpace(cfg.KubectlATEBin),
			endpoint:  strings.TrimSpace(cfg.ATEAPIEndpoint),
			tokenFile: strings.TrimSpace(cfg.ATETokenFile),
			timeout:   30 * time.Second,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		xplaneURL:     xplaneURL,
		ateBridgeURL:  ateBridgeURL,
		atespace:      atespace,
		actorTemplate: template,
		selfURL:       selfURL,
		publicURL:     publicURL,
		upstreamModel: upstreamModel,
		maxTurns:      maxTurns,
		turnTimeout:   turnTimeout,
		maxBodyBytes:  maxBody,
		httpClient:    httpClient,
		ensurer:       ensurer,
		ctx:           ctx,
		cancel:        cancel,
		inferWaiters:  make(map[string]chan decodedInferResult),
		toolWaiters:   make(map[string]chan toolExecResult),
		knownActors:   make(map[string]bool),
		actorLocks:    make(map[string]*sync.Mutex),
		tasks:         make(map[string]*a2aTask),
	}, nil
}

// Close cancels internal server state.
func (s *Server) Close() {
	s.cancel()
}

// ServeHTTP dispatches OpenAI-compatible, callback, health, and A2A routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	path := r.URL.Path
	trimmed := strings.TrimSuffix(path, "/")
	if trimmed == "" {
		trimmed = "/"
	}

	switch {
	case (trimmed == "/healthz" || trimmed == "/readyz") && r.Method == http.MethodGet:
		s.handleHealthz(w)
	case trimmed == "/v1/models" && r.Method == http.MethodGet:
		s.handleModels(w)
	case trimmed == "/v1/chat/completions" && r.Method == http.MethodPost:
		s.handleChatCompletions(w, r)
	case trimmed == "/v1/tools/execute" && r.Method == http.MethodPost:
		s.handleSyncToolExecute(w, r)
	case trimmed == "/v1/actors/ensure" && r.Method == http.MethodPost:
		s.handleEnsureActor(w, r)
	case trimmed == "/callbacks/infer" && r.Method == http.MethodPost:
		s.handleInferCallback(w, r)
	case trimmed == "/callbacks/tool" && r.Method == http.MethodPost:
		s.handleToolCallback(w, r)
	case (trimmed == "/.well-known/agent.json" || trimmed == "/.well-known/agent-card.json") && r.Method == http.MethodGet:
		s.handleAgentCard(w)
	case (trimmed == "/" || trimmed == "/a2a") && r.Method == http.MethodPost:
		s.handleA2ARPC(w, r)
	case trimmed == "/" && r.Method == http.MethodGet:
		s.handleAgentCard(w)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"service":          "topo2-chat-gateway",
		"xplane_url":       s.xplaneURL,
		"atespace":         s.atespace,
		"actor_template":   s.actorTemplate,
		"upstream_model":   s.upstreamModel,
		"requests_total":   s.requestsTotal.Load(),
		"tool_calls_total": s.toolCallsTotal.Load(),
		"actors_created":   s.actorsCreated.Load(),
		"errors_total":     s.errorsTotal.Load(),
	})
}

func (s *Server) handleModels(w http.ResponseWriter) {
	now := time.Now().Unix()
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data": []map[string]any{
			{
				"id":       modelGVisor,
				"object":   "model",
				"created":  now,
				"owned_by": "xplane-topo2",
			},
			{
				"id":       modelAsync,
				"object":   "model",
				"created":  now,
				"owned_by": "xplane-topo2",
			},
		},
	})
}

// --- OpenAI Chat Completions wire types ---

type chatCompletionRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Stream      bool          `json:"stream"`
	Temperature *float64      `json:"temperature,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	User        string        `json:"user,omitempty"`
}

type chatMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type upstreamChatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int         `json:"index"`
		Message      chatMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

type decodedInferResult struct {
	ID           string
	StatusCode   int
	ErrorCode    string
	ErrorMessage string
	Payload      *upstreamChatResponse
	RawPayload   string
}

type toolExecResult struct {
	RequestID      string  `json:"request_id"`
	SessionID      string  `json:"session_id"`
	ActorID        string  `json:"actor_id"`
	TurnIndex      int     `json:"turn_index"`
	ToolName       string  `json:"tool_name"`
	RouteTarget    string  `json:"route_target"`
	Stateful       bool    `json:"stateful"`
	ExecDurationMs float64 `json:"exec_duration_ms"`
	WakeWaitMs     float64 `json:"wake_wait_ms"`
	WasPrewarmed   bool    `json:"was_prewarmed"`
	Output         string  `json:"output"`
	ErrorMessage   string  `json:"error_message"`
}

type agentRunResult struct {
	FinalText        string
	Badges           []string
	SessionID        string
	ActorRef         string
	DispatchMode     string
	ToolExecutions   int
	PromptTokens     int
	CompletionTokens int
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, openAIError(err.Error(), "invalid_request_error"))
		return
	}
	var req chatCompletionRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, openAIError(fmt.Sprintf("invalid JSON: %v", err), "invalid_request_error"))
		return
	}
	if len(req.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, openAIError("messages must not be empty", "invalid_request_error"))
		return
	}

	modelID := strings.TrimSpace(req.Model)
	if modelID == "" {
		modelID = modelGVisor
	}
	sessionID := resolveSessionID(r, req)
	s.requestsTotal.Add(1)

	compID := "chatcmpl-topo2-" + randomHex(8)
	created := time.Now().Unix()

	if !req.Stream {
		res, err := s.runAgentLoop(r.Context(), modelID, sessionID, req.Messages, req.Temperature, req.MaxTokens, nil)
		if err != nil {
			s.errorsTotal.Add(1)
			log.Printf("chat completion failed session=%s model=%s err=%v", sessionID, modelID, err)
			writeJSON(w, http.StatusBadGateway, openAIError(err.Error(), "server_error"))
			return
		}
		var full strings.Builder
		for _, badge := range res.Badges {
			full.WriteString(badge)
		}
		full.WriteString(res.FinalText)

		w.Header().Set(headerAgentSessionID, res.SessionID)
		w.Header().Set(headerTargetActor, res.ActorRef)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      compID,
			"object":  "chat.completion",
			"created": created,
			"model":   modelID,
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": full.String(),
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     res.PromptTokens,
				"completion_tokens": res.CompletionTokens,
				"total_tokens":      res.PromptTokens + res.CompletionTokens,
			},
		})
		return
	}

	// Streaming SSE mode: flush tool badges live as each xplane tool completes.
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, openAIError("streaming unsupported by HTTP response writer", "server_error"))
		return
	}

	actorName := deriveActorName(sessionID)
	actorRef := s.atespace + "/" + actorName

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set(headerAgentSessionID, sessionID)
	w.Header().Set(headerTargetActor, actorRef)
	w.WriteHeader(http.StatusOK)

	writeSSEChunk := func(delta map[string]any, finishReason any) {
		chunk := map[string]any{
			"id":      compID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   modelID,
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         delta,
					"finish_reason": finishReason,
				},
			},
		}
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		flusher.Flush()
	}

	// Initial role delta per OpenAI SSE convention.
	writeSSEChunk(map[string]any{"role": "assistant", "content": ""}, nil)

	res, err := s.runAgentLoop(r.Context(), modelID, sessionID, req.Messages, req.Temperature, req.MaxTokens, func(text string) {
		if text != "" {
			writeSSEChunk(map[string]any{"content": text}, nil)
		}
	})
	if err != nil {
		s.errorsTotal.Add(1)
		log.Printf("streaming chat completion failed session=%s model=%s err=%v", sessionID, modelID, err)
		writeSSEChunk(map[string]any{"content": fmt.Sprintf("\n\n**Error:** %s\n", err.Error())}, "stop")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}

	if res.FinalText != "" {
		writeSSEChunk(map[string]any{"content": res.FinalText}, nil)
	}
	writeSSEChunk(map[string]any{}, "stop")
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	flusher.Flush()
}

type ensureActorRequest struct {
	SessionID string `json:"session_id"`
	ActorID   string `json:"actor_id,omitempty"`
}

type syncToolExecRequest struct {
	SessionID string          `json:"session_id"`
	ActorID   string          `json:"actor_id,omitempty"`
	TurnIndex int             `json:"turn_index,omitempty"`
	ToolName  string          `json:"tool_name"`
	ArgsJSON  string          `json:"args_json,omitempty"`
	Args      json.RawMessage `json:"args,omitempty"`
}

func (s *Server) resolveRequestedActor(r *http.Request, sessionID, bodyActorID string) (string, string, error) {
	raw := strings.TrimSpace(bodyActorID)
	if raw == "" {
		raw = strings.TrimSpace(r.Header.Get(headerTargetActor))
	}
	if raw == "" {
		name := deriveActorName(sessionID)
		return name, s.atespace + "/" + name, nil
	}
	as := s.atespace
	name := raw
	if strings.Contains(raw, "/") {
		parts := strings.Split(raw, "/")
		if len(parts) != 2 {
			return "", "", fmt.Errorf("invalid actor_id %q: expected <atespace>/<actor> or <actor>", raw)
		}
		as = strings.TrimSpace(parts[0])
		name = strings.TrimSpace(parts[1])
		if as != s.atespace {
			return "", "", fmt.Errorf("actor atespace %q does not match allowed atespace %q", as, s.atespace)
		}
	}
	if !validNameRE.MatchString(name) {
		return "", "", fmt.Errorf("invalid actor name %q", name)
	}
	return name, as + "/" + name, nil
}

func canonicalizeToolName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "run_sandbox_shell":
		return "Bash"
	case "read_sandbox_file":
		return "Read"
	case "write_sandbox_file":
		return "Write"
	case "web_search_stateless":
		return "WebSearch"
	default:
		return trimmed
	}
}

func isStatefulToolName(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "bash", "edit", "write", "read", "grep", "glob",
		"shell", "shell_command", "exec_command", "multiedit",
		"notebookedit", "apply_patch", "write_stdin", "exec", "run", "view_image":
		return true
	default:
		return false
	}
}

func (s *Server) handleEnsureActor(w http.ResponseWriter, r *http.Request) {
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, openAIError(err.Error(), "invalid_request_error"))
		return
	}
	var req ensureActorRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, openAIError(fmt.Sprintf("invalid JSON: %v", err), "invalid_request_error"))
			return
		}
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.Header.Get(headerAgentSessionID))
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.Header.Get(headerSessionID))
	}
	if !isUsableSessionID(sessionID) {
		writeJSON(w, http.StatusBadRequest, openAIError("session_id is required", "invalid_request_error"))
		return
	}
	actorName, actorRef, err := s.resolveRequestedActor(r, sessionID, req.ActorID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, openAIError(err.Error(), "invalid_request_error"))
		return
	}
	if err := s.ensureActor(r.Context(), actorName); err != nil {
		s.errorsTotal.Add(1)
		writeJSON(w, http.StatusBadGateway, openAIError(err.Error(), "server_error"))
		return
	}
	w.Header().Set(headerAgentSessionID, sessionID)
	w.Header().Set(headerTargetActor, actorRef)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": sessionID,
		"actor_id":   actorRef,
		"actor_name": actorName,
		"atespace":   s.atespace,
		"template":   s.actorTemplate,
	})
}

func (s *Server) handleSyncToolExecute(w http.ResponseWriter, r *http.Request) {
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, openAIError(err.Error(), "invalid_request_error"))
		return
	}
	var req syncToolExecRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, openAIError(fmt.Sprintf("invalid JSON: %v", err), "invalid_request_error"))
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.Header.Get(headerAgentSessionID))
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.Header.Get(headerSessionID))
	}
	if !isUsableSessionID(sessionID) {
		writeJSON(w, http.StatusBadRequest, openAIError("session_id is required", "invalid_request_error"))
		return
	}
	canonicalTool := canonicalizeToolName(req.ToolName)
	if canonicalTool == "" {
		writeJSON(w, http.StatusBadRequest, openAIError("tool_name is required", "invalid_request_error"))
		return
	}
	actorName, actorRef, err := s.resolveRequestedActor(r, sessionID, req.ActorID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, openAIError(err.Error(), "invalid_request_error"))
		return
	}

	argsJSON := strings.TrimSpace(req.ArgsJSON)
	if argsJSON == "" && len(bytes.TrimSpace(req.Args)) > 0 {
		argsJSON = strings.TrimSpace(string(req.Args))
	}
	if argsJSON == "" {
		argsJSON = "{}"
	}
	var parsedArgs map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &parsedArgs); err != nil {
		writeJSON(w, http.StatusBadRequest, openAIError(fmt.Sprintf("args_json must be a JSON object: %v", err), "invalid_request_error"))
		return
	}

	if isStatefulToolName(canonicalTool) {
		if err := s.ensureActor(r.Context(), actorName); err != nil {
			s.errorsTotal.Add(1)
			writeJSON(w, http.StatusBadGateway, openAIError(err.Error(), "server_error"))
			return
		}
	}

	s.toolCallsTotal.Add(1)
	res, err := s.submitAndWaitTool(r.Context(), sessionID, actorRef, req.TurnIndex, canonicalTool, argsJSON)
	if err != nil {
		s.errorsTotal.Add(1)
		writeJSON(w, http.StatusBadGateway, openAIError(err.Error(), "server_error"))
		return
	}

	w.Header().Set(headerAgentSessionID, sessionID)
	w.Header().Set(headerTargetActor, actorRef)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) runAgentLoop(
	ctx context.Context,
	modelID string,
	sessionID string,
	inputMessages []chatMessage,
	temperature *float64,
	maxTokens int,
	onProgress func(string),
) (agentRunResult, error) {
	actorName := deriveActorName(sessionID)
	actorRef := s.atespace + "/" + actorName

	if err := s.ensureActor(ctx, actorName); err != nil {
		return agentRunResult{}, fmt.Errorf("ensure actor %s: %w", actorRef, err)
	}

	dispatchMode := "direct-stream"
	if strings.EqualFold(strings.TrimSpace(modelID), modelAsync) {
		dispatchMode = "pubsub"
	}

	messages := normalizeMessages(inputMessages)
	tempVal := 0.1
	if temperature != nil {
		tempVal = *temperature
	}
	if maxTokens <= 0 || maxTokens > 4096 {
		maxTokens = 1024
	}

	res := agentRunResult{
		SessionID:    sessionID,
		ActorRef:     actorRef,
		DispatchMode: dispatchMode,
	}

	for turn := 0; turn < s.maxTurns; turn++ {
		allowTools := turn < s.maxTurns-1
		inferRes, err := s.submitAndWaitInfer(ctx, sessionID, actorRef, dispatchMode, turn, messages, tempVal, maxTokens, allowTools)
		if err != nil {
			return res, fmt.Errorf("turn %d inference: %w", turn, err)
		}
		if inferRes.StatusCode != http.StatusOK || inferRes.Payload == nil || len(inferRes.Payload.Choices) == 0 {
			return res, fmt.Errorf("turn %d upstream inference HTTP %d (%s): %s",
				turn, inferRes.StatusCode, inferRes.ErrorCode, inferRes.ErrorMessage)
		}

		res.PromptTokens += inferRes.Payload.Usage.PromptTokens
		res.CompletionTokens += inferRes.Payload.Usage.CompletionTokens

		assistantMsg := inferRes.Payload.Choices[0].Message
		if len(assistantMsg.ToolCalls) == 0 {
			res.FinalText = cleanModelText(extractTextContent(assistantMsg.Content))
			return res, nil
		}

		messages = append(messages, assistantMsg)

		for idx, tc := range assistantMsg.ToolCalls {
			toolName := strings.TrimSpace(tc.Function.Name)
			if toolName == "" {
				return res, fmt.Errorf("turn %d tool_call[%d] missing function name", turn, idx)
			}
			argsJSON := strings.TrimSpace(tc.Function.Arguments)
			if argsJSON == "" {
				argsJSON = "{}"
			}
			tcID := strings.TrimSpace(tc.ID)
			if tcID == "" {
				tcID = fmt.Sprintf("call_%s_t%d_%d", randomHex(4), turn, idx)
			}

			s.toolCallsTotal.Add(1)
			res.ToolExecutions++

			toolRes, err := s.submitAndWaitTool(ctx, sessionID, actorRef, turn, toolName, argsJSON)
			if err != nil {
				return res, fmt.Errorf("turn %d tool %s: %w", turn, toolName, err)
			}

			badge := formatToolBadge(toolName, argsJSON, toolRes)
			res.Badges = append(res.Badges, badge)
			if onProgress != nil {
				onProgress(badge)
			}

			toolContent := formatToolResultForLLM(toolRes)
			messages = append(messages, chatMessage{
				Role:       "tool",
				ToolCallID: tcID,
				Name:       toolName,
				Content:    toolContent,
			})
		}
	}

	return res, fmt.Errorf("agent loop exceeded max turns (%d) without final answer", s.maxTurns)
}

func (s *Server) ensureActor(ctx context.Context, actorName string) error {
	s.actorMu.Lock()
	if s.knownActors[actorName] {
		s.actorMu.Unlock()
		return nil
	}
	lock, ok := s.actorLocks[actorName]
	if !ok {
		lock = &sync.Mutex{}
		s.actorLocks[actorName] = lock
	}
	s.actorMu.Unlock()

	lock.Lock()
	defer lock.Unlock()

	s.actorMu.Lock()
	if s.knownActors[actorName] {
		s.actorMu.Unlock()
		return nil
	}
	s.actorMu.Unlock()

	if err := s.ensurer.EnsureActor(ctx, s.atespace, s.actorTemplate, actorName); err != nil {
		return err
	}

	s.actorMu.Lock()
	s.knownActors[actorName] = true
	s.actorMu.Unlock()
	s.actorsCreated.Add(1)
	log.Printf("actor ensured: %s/%s (template=%s)", s.atespace, actorName, s.actorTemplate)
	return nil
}

func (s *Server) submitAndWaitInfer(
	ctx context.Context,
	sessionID string,
	actorRef string,
	dispatchMode string,
	turn int,
	messages []chatMessage,
	temperature float64,
	maxTokens int,
	allowTools bool,
) (decodedInferResult, error) {
	reqID := fmt.Sprintf("cg-infer-%s-t%d-%s", sanitizeID(sessionID, 12), turn, randomHex(4))
	ch := s.registerInferWaiter(reqID)
	defer s.cleanupInferWaiter(reqID)

	llmPayload := map[string]any{
		"model":                s.upstreamModel,
		"messages":             messages,
		"temperature":          temperature,
		"max_tokens":           maxTokens,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
	}
	if allowTools {
		llmPayload["tools"] = defaultTools
		llmPayload["tool_choice"] = "auto"
	}

	reqBody := map[string]any{
		"request_id":   reqID,
		"session_id":   sessionID,
		"actor_id":     actorRef,
		"actor_role":   "tool-executor",
		"turn_index":   turn,
		"model":        s.upstreamModel,
		"endpoint":     "/v1/chat/completions",
		"has_tools":    allowTools,
		"callback_url": fmt.Sprintf("%s/callbacks/infer?req_id=%s", s.selfURL, url.QueryEscape(reqID)),
		"metadata": map[string]string{
			"dispatch_mode": dispatchMode,
			"source":        "topo2-chat-gateway",
		},
		"payload": llmPayload,
	}
	if dispatchMode == "direct-stream" && allowTools {
		reqBody["frame1_callback_url"] = s.selfURL + "/healthz"
	}

	status, respBody, err := s.postJSON(ctx, s.xplaneURL+"/v1/inference/background", reqBody, map[string]string{
		headerAgentSessionID: sessionID,
		headerTargetActor:    actorRef,
		headerActorRole:      "tool-executor",
	})
	if err != nil {
		return decodedInferResult{}, fmt.Errorf("POST xplane /v1/inference/background: %w", err)
	}
	if status != http.StatusAccepted {
		return decodedInferResult{}, fmt.Errorf("xplane /v1/inference/background returned HTTP %d: %s", status, strings.TrimSpace(string(respBody)))
	}

	waitCtx, cancel := context.WithTimeout(ctx, s.turnTimeout)
	defer cancel()
	select {
	case res := <-ch:
		return res, nil
	case <-waitCtx.Done():
		return decodedInferResult{}, fmt.Errorf("timed out waiting for infer callback %s: %w", reqID, waitCtx.Err())
	}
}

func (s *Server) submitAndWaitTool(
	ctx context.Context,
	sessionID string,
	actorRef string,
	turn int,
	toolName string,
	argsJSON string,
) (toolExecResult, error) {
	reqID := fmt.Sprintf("cg-tool-%s-t%d-%s", sanitizeID(sessionID, 12), turn, randomHex(4))
	ch := s.registerToolWaiter(reqID)
	defer s.cleanupToolWaiter(reqID)

	reqBody := map[string]any{
		"request_id":   reqID,
		"session_id":   sessionID,
		"actor_id":     actorRef,
		"actor_role":   "tool-executor",
		"turn_index":   turn,
		"tool_name":    toolName,
		"args_json":    argsJSON,
		"callback_url": fmt.Sprintf("%s/callbacks/tool?req_id=%s", s.selfURL, url.QueryEscape(reqID)),
	}

	status, respBody, err := s.postJSON(ctx, s.xplaneURL+"/v1/tools/execute", reqBody, map[string]string{
		headerAgentSessionID: sessionID,
		headerTargetActor:    actorRef,
		headerActorRole:      "tool-executor",
	})
	if err != nil {
		return toolExecResult{}, fmt.Errorf("POST xplane /v1/tools/execute: %w", err)
	}
	if status != http.StatusAccepted {
		return toolExecResult{}, fmt.Errorf("xplane /v1/tools/execute returned HTTP %d: %s", status, strings.TrimSpace(string(respBody)))
	}

	waitCtx, cancel := context.WithTimeout(ctx, s.turnTimeout)
	defer cancel()
	select {
	case res := <-ch:
		return res, nil
	case <-waitCtx.Done():
		return toolExecResult{}, fmt.Errorf("timed out waiting for tool callback %s: %w", reqID, waitCtx.Err())
	}
}

func (s *Server) handleInferCallback(w http.ResponseWriter, r *http.Request) {
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	decoded, err := decodeInferEnvelope(raw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	reqID := strings.TrimSpace(r.URL.Query().Get("req_id"))
	if reqID == "" {
		reqID = decoded.ID
	}
	s.waiterMu.Lock()
	ch, ok := s.inferWaiters[reqID]
	if ok {
		delete(s.inferWaiters, reqID)
	}
	s.waiterMu.Unlock()
	if ok {
		select {
		case ch <- decoded:
		default:
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleToolCallback(w http.ResponseWriter, r *http.Request) {
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var res toolExecResult
	if err := json.Unmarshal(raw, &res); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid tool callback JSON: %v", err)})
		return
	}
	reqID := strings.TrimSpace(r.URL.Query().Get("req_id"))
	if reqID == "" {
		reqID = strings.TrimSpace(res.RequestID)
	}
	s.waiterMu.Lock()
	ch, ok := s.toolWaiters[reqID]
	if ok {
		delete(s.toolWaiters, reqID)
	}
	s.waiterMu.Unlock()
	if ok {
		select {
		case ch <- res:
		default:
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) registerInferWaiter(reqID string) chan decodedInferResult {
	ch := make(chan decodedInferResult, 1)
	s.waiterMu.Lock()
	s.inferWaiters[reqID] = ch
	s.waiterMu.Unlock()
	return ch
}

func (s *Server) cleanupInferWaiter(reqID string) {
	s.waiterMu.Lock()
	delete(s.inferWaiters, reqID)
	s.waiterMu.Unlock()
}

func (s *Server) registerToolWaiter(reqID string) chan toolExecResult {
	ch := make(chan toolExecResult, 1)
	s.waiterMu.Lock()
	s.toolWaiters[reqID] = ch
	s.waiterMu.Unlock()
	return ch
}

func (s *Server) cleanupToolWaiter(reqID string) {
	s.waiterMu.Lock()
	delete(s.toolWaiters, reqID)
	s.waiterMu.Unlock()
}

func (s *Server) postJSON(ctx context.Context, target string, payload any, headers map[string]string) (int, []byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, s.maxBodyBytes))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

// decodeInferEnvelope decodes either a GCP PubSubPushEnvelope wrapping an
// llm-d-async ResultMessage or a direct ResultMessage payload.
func decodeInferEnvelope(raw []byte) (decodedInferResult, error) {
	var outer struct {
		Message *struct {
			Data string `json:"data"`
		} `json:"message"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return decodedInferResult{}, fmt.Errorf("decode callback JSON: %w", err)
	}
	inner := raw
	if outer.Message != nil && strings.TrimSpace(outer.Message.Data) != "" {
		b, err := base64.StdEncoding.DecodeString(outer.Message.Data)
		if err != nil {
			return decodedInferResult{}, fmt.Errorf("decode base64 pubsub envelope: %w", err)
		}
		inner = b
	}

	var msg struct {
		ID           string          `json:"id"`
		RequestID    string          `json:"request_id"`
		StatusCode   int             `json:"status_code"`
		ErrorCode    string          `json:"error_code"`
		ErrorMessage string          `json:"error_message"`
		Payload      json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(inner, &msg); err != nil {
		return decodedInferResult{}, fmt.Errorf("decode result message: %w", err)
	}

	id := strings.TrimSpace(msg.ID)
	if id == "" {
		id = strings.TrimSpace(msg.RequestID)
	}
	out := decodedInferResult{
		ID:           id,
		StatusCode:   msg.StatusCode,
		ErrorCode:    msg.ErrorCode,
		ErrorMessage: msg.ErrorMessage,
	}

	trimmedPayload := bytes.TrimSpace(msg.Payload)
	if len(trimmedPayload) > 0 && string(trimmedPayload) != "null" {
		var payloadBytes []byte
		if trimmedPayload[0] == '"' {
			var asStr string
			if err := json.Unmarshal(trimmedPayload, &asStr); err == nil {
				payloadBytes = []byte(asStr)
				out.RawPayload = asStr
			}
		} else {
			payloadBytes = trimmedPayload
			out.RawPayload = string(trimmedPayload)
		}
		if len(bytes.TrimSpace(payloadBytes)) > 0 {
			var parsed upstreamChatResponse
			if err := json.Unmarshal(payloadBytes, &parsed); err == nil && len(parsed.Choices) > 0 {
				out.Payload = &parsed
			}
		}
	}
	return out, nil
}

func resolveSessionID(r *http.Request, req chatCompletionRequest) string {
	candidates := []string{
		r.Header.Get(headerAgentSessionID),
		r.Header.Get(headerSessionID),
		r.Header.Get(headerOpenWebUIChat),
		req.User,
	}
	for _, c := range candidates {
		cleaned := strings.TrimSpace(c)
		if isUsableSessionID(cleaned) {
			return cleaned
		}
	}
	// Deterministic fallback on first user message when UI sends an unresolved placeholder
	// (e.g., LibreChat's initial turn before conversationId exists).
	for _, m := range req.Messages {
		if m.Role == "user" {
			if txt := strings.TrimSpace(extractTextContent(m.Content)); txt != "" {
				h := sha256.Sum256([]byte("msg:" + txt))
				return "chat-" + hex.EncodeToString(h[:6])
			}
		}
	}
	return "chat-" + randomHex(6)
}

func isUsableSessionID(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	if lower == "undefined" || lower == "null" || lower == "new" {
		return false
	}
	if strings.Contains(s, "{{") || strings.Contains(s, "}}") {
		return false
	}
	return true
}

func deriveActorName(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return "agent-" + hex.EncodeToString(sum[:4])
}

func normalizeMessages(in []chatMessage) []chatMessage {
	hasSystem := false
	out := make([]chatMessage, 0, len(in)+1)
	for _, m := range in {
		if strings.EqualFold(strings.TrimSpace(m.Role), "system") {
			hasSystem = true
		}
		out = append(out, chatMessage{
			Role:       m.Role,
			Content:    extractTextContent(m.Content),
			ToolCalls:  m.ToolCalls,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		})
	}
	if !hasSystem {
		out = append([]chatMessage{{Role: "system", Content: defaultSystemPrompt}}, out...)
	}
	return out
}

func extractTextContent(content any) string {
	switch v := content.(type) {
	case nil:
		return ""
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(t)
				}
			}
		}
		return sb.String()
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(b)
	}
}

func cleanModelText(text string) string {
	cleaned := thinkBlockRE.ReplaceAllString(text, "")
	return strings.TrimSpace(cleaned)
}

func formatToolBadge(toolName, argsJSON string, res toolExecResult) string {
	targetLabel := "Stateless Pool"
	if res.Stateful {
		if res.ActorID != "" {
			targetLabel = fmt.Sprintf("gVisor Actor %s", res.ActorID)
		} else {
			targetLabel = "gVisor Actor"
		}
	} else if res.RouteTarget != "" {
		targetLabel = fmt.Sprintf("Stateless Pool %s", res.RouteTarget)
	}

	status := "exit 0"
	if strings.TrimSpace(res.ErrorMessage) != "" {
		status = "error: " + truncateStr(strings.TrimSpace(res.ErrorMessage), 80)
	}

	var detail string
	var parsedArgs map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &parsedArgs); err == nil {
		if cmd, ok := parsedArgs["command"].(string); ok && strings.TrimSpace(cmd) != "" {
			detail = fmt.Sprintf(" (`%s`)", truncateStr(strings.TrimSpace(cmd), 60))
		} else if q, ok := parsedArgs["query"].(string); ok && strings.TrimSpace(q) != "" {
			detail = fmt.Sprintf(" (`%s`)", truncateStr(strings.TrimSpace(q), 60))
		} else if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
			detail = fmt.Sprintf(" (`%s`)", truncateStr(strings.TrimSpace(p), 60))
		}
	}

	timing := fmt.Sprintf("%.1fms", res.ExecDurationMs)
	if res.Stateful && res.WakeWaitMs > 0 {
		timing = fmt.Sprintf("exec %.1fms, wake %.1fms", res.ExecDurationMs, res.WakeWaitMs)
	}
	return fmt.Sprintf("> Tool: `%s`%s [%s | %s] -> %s\n\n", toolName, detail, targetLabel, timing, status)
}

func formatToolResultForLLM(res toolExecResult) string {
	var sb strings.Builder
	if res.Stateful {
		fmt.Fprintf(&sb, "[route=gvisor-actor actor=%s exec_ms=%.1f wake_ms=%.1f]\n", res.ActorID, res.ExecDurationMs, res.WakeWaitMs)
	} else {
		fmt.Fprintf(&sb, "[route=%s exec_ms=%.1f]\n", res.RouteTarget, res.ExecDurationMs)
	}
	if strings.TrimSpace(res.Output) != "" {
		sb.WriteString(truncateStr(res.Output, 4000))
	}
	if strings.TrimSpace(res.ErrorMessage) != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString("error: ")
		sb.WriteString(res.ErrorMessage)
	}
	return sb.String()
}

func buildDefaultTools() []map[string]any {
	return []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "Bash",
				"description": "Execute a shell command inside the stateful gVisor sandbox workspace (/workspace).",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{
							"type":        "string",
							"description": "Shell command to execute inside the gVisor sandbox.",
						},
					},
					"required": []string{"command"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "Read",
				"description": "Read the contents of a file inside the gVisor sandbox workspace.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{
							"type":        "string",
							"description": "Relative or /workspace file path to read.",
						},
					},
					"required": []string{"path"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "Write",
				"description": "Write text content to a file inside the gVisor sandbox workspace.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{
							"type":        "string",
							"description": "Relative or /workspace file path to write.",
						},
						"content": map[string]any{
							"type":        "string",
							"description": "Full text content to write to the file.",
						},
					},
					"required": []string{"path", "content"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "WebSearch",
				"description": "Search technical documentation via the stateless tool pool without waking the gVisor sandbox.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{
							"type":        "string",
							"description": "Technical search query.",
						},
					},
					"required": []string{"query"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "TodoWrite",
				"description": "Record a structured task list via the stateless tool pool.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"todos": map[string]any{
							"type": "array",
							"items": map[string]any{
								"type": "string",
							},
						},
					},
					"required": []string{"todos"},
				},
			},
		},
	}
}

func validateHTTPURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("URL must not be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return fmt.Errorf("invalid http(s) URL %q", raw)
	}
	return nil
}

func readBoundedBody(r *http.Request, maxBytes int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	_ = r.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, errors.New("request body exceeds limit")
	}
	return raw, nil
}

func setCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Session-Id, X-Agent-Session-Id, X-OpenWebUI-Chat-Id, Ate-Target-Actor")
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func openAIError(msg, errType string) map[string]any {
	return map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
		},
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func sanitizeID(s string, maxLen int) string {
	var sb strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			sb.WriteRune(r)
			if sb.Len() >= maxLen {
				break
			}
		}
	}
	if sb.Len() == 0 {
		return "sess"
	}
	return sb.String()
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
