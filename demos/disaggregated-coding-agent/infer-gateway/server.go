// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/llm-d-incubation/llm-d-demos/demos/disaggregated-coding-agent/pkg/tracelab"
)

const (
	defaultMaxBodyBytes   = 4 << 20
	defaultRequestTimeout = 180 * time.Second
	maxCachedPrefixes     = 512

	headerSessionID       = "X-Agent-Session-Id"
	headerLegacySessionID = "X-Session-Id"
	headerHermesSessionID = "X-Hermes-Session-Id"
	headerInferenceObj    = "x-llm-d-inference-objective"
	headerCPOKVPrefetch   = "X-CPO-KV-Prefetch"
	headerLLMWaitEstimate = "X-LLM-Wait-Estimate-Ms"
	headerLLMQueueDepth   = "X-LLM-Queue-Depth"
)

// Config configures the Topology 2 Inference Gateway Adapter.
type Config struct {
	DirectStreamURL  string
	DefaultModel     string
	PubSub           *PubSubClient
	PubSubPullers    int
	Estimator        *tracelab.Estimator
	KVOffloadEnabled bool
	MaxBodyBytes     int64
	RequestTimeout   time.Duration
	HTTPClient       *http.Client
	StreamClient     *http.Client
}

// AsyncInferRequest describes an async background inference request.
type AsyncInferRequest struct {
	RequestID         string            `json:"request_id"`
	SessionID         string            `json:"session_id"`
	ActorID           string            `json:"actor_id,omitempty"`
	ActorRole         string            `json:"actor_role,omitempty"`
	TurnIndex         int               `json:"turn_index"`
	Endpoint          string            `json:"endpoint,omitempty"`
	Model             string            `json:"model,omitempty"`
	PrefixHash        string            `json:"prefix_hash,omitempty"`
	InputTokensTotal  int               `json:"input_tokens_total,omitempty"`
	PrefixTokens      int               `json:"prefix_tokens,omitempty"`
	NewlyAppendTokens int               `json:"newly_append_tokens,omitempty"`
	EstOutputTokens   int               `json:"est_output_tokens,omitempty"`
	PrimaryToolName   string            `json:"primary_tool_name,omitempty"`
	HasTools          bool              `json:"has_tools,omitempty"`
	CallbackURL       string            `json:"callback_url"`
	Frame1CallbackURL string            `json:"frame1_callback_url,omitempty"`
	Metadata          map[string]string `json:"metadata,omitempty"`
	Payload           json.RawMessage   `json:"payload,omitempty"`
}

// KVHint describes a KV cache archive or prefetch control hint.
type KVHint struct {
	SessionID  string `json:"session_id"`
	Action     string `json:"action"`
	SourceTier string `json:"source_tier,omitempty"`
	TargetTier string `json:"target_tier,omitempty"`
	Reason     string `json:"reason,omitempty"`
	TurnIndex  int    `json:"turn_index,omitempty"`
}

// AutoscalerSignals describes queue depth and GPU replica recommendations.
type AutoscalerSignals struct {
	InferQueueDepth         int  `json:"infer_queue_depth"`
	ToolQueueDepth          int  `json:"tool_queue_depth"`
	PeakInferQueueDepth     int  `json:"peak_infer_queue_depth"`
	PeakToolQueueDepth      int  `json:"peak_tool_queue_depth"`
	RecommendedGPUReplicas  int  `json:"recommended_gpu_replicas"`
	RecommendedActorWorkers int  `json:"recommended_actor_workers"`
	InferDegraded           bool `json:"infer_degraded,omitempty"`
	ToolDegraded            bool `json:"tool_degraded,omitempty"`
}

type pendingPubSubReq struct {
	RequestID   string
	SessionID   string
	CallbackURL string
	ResultCh    chan ResultMessage
	ReqPayload  []byte
	CreatedAt   time.Time
}

type cachedSessionPrefix struct {
	Model     string
	Messages  []json.RawMessage
	Tools     json.RawMessage
	UpdatedAt time.Time
}

// Server implements the real Topology 2 Inference Gateway Adapter supporting
// both GCP Pub/Sub + llm-d-async:v1.1.0 and SSE Streaming + Frame-1 Early
// Notification, plus real Plane B vLLM OffloadingConnector KV archive/prefetch.
type Server struct {
	directStreamURL string
	defaultModel    string
	pubsub          *PubSubClient
	estimator       *tracelab.Estimator
	maxBodyBytes    int64
	requestTimeout  time.Duration
	httpClient      *http.Client
	streamClient    *http.Client

	kvOffloadEnabled atomic.Bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	inFlight               atomic.Int64
	peakQueueDepth         atomic.Int64
	pubsubPublished        atomic.Int64
	pubsubPublishErr       atomic.Int64
	pubsubDelivered        atomic.Int64
	pubsubPullErr          atomic.Int64
	streamRequests         atomic.Int64
	streamErrors           atomic.Int64
	frame1SentCount        atomic.Int64
	frame1StatefulCount    atomic.Int64
	frame1StatelessCount   atomic.Int64
	frame1Errors           atomic.Int64
	callbackErrors         atomic.Int64
	kvOffloadCalls         atomic.Int64
	kvPrefetchCalls        atomic.Int64
	kvPrefetchVLLMOK       atomic.Int64
	kvPrefetchVLLMErr      atomic.Int64
	kvOffloadGatedRequests atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]*pendingPubSubReq

	kvMu            sync.Mutex
	sessionKVTiers  map[string]string
	sessionPrefixes map[string]cachedSessionPrefix
}

// NewServer validates cfg, starts Pub/Sub result pullers when configured, and
// returns a ready Server.
func NewServer(cfg Config) (*Server, error) {
	streamURL := strings.TrimRight(strings.TrimSpace(cfg.DirectStreamURL), "/")
	if streamURL != "" {
		if err := validateHTTPURL(streamURL); err != nil {
			return nil, fmt.Errorf("infer-gateway: direct-stream-url: %w", err)
		}
	}
	if streamURL == "" && cfg.PubSub == nil {
		return nil, errors.New("infer-gateway: at least one of direct-stream-url or pubsub must be configured")
	}

	defModel := strings.TrimSpace(cfg.DefaultModel)
	if defModel == "" {
		defModel = "Qwen/Qwen3-32B"
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxBodyBytes
	}
	reqTimeout := cfg.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = defaultRequestTimeout
	}
	est := cfg.Estimator
	if est == nil {
		est = tracelab.NewDefaultEstimator()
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
	streamClient := cfg.StreamClient
	if streamClient == nil {
		streamClient = &http.Client{
			Timeout: reqTimeout + 30*time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        128,
				MaxIdleConnsPerHost: 64,
				IdleConnTimeout:     90 * time.Second,
			},
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		directStreamURL: streamURL,
		defaultModel:    defModel,
		pubsub:          cfg.PubSub,
		estimator:       est,
		maxBodyBytes:    maxBody,
		requestTimeout:  reqTimeout,
		httpClient:      httpClient,
		streamClient:    streamClient,
		ctx:             ctx,
		cancel:          cancel,
		pending:         make(map[string]*pendingPubSubReq),
		sessionKVTiers:  make(map[string]string),
		sessionPrefixes: make(map[string]cachedSessionPrefix),
	}
	s.kvOffloadEnabled.Store(cfg.KVOffloadEnabled)

	if s.pubsub != nil {
		pullers := cfg.PubSubPullers
		if pullers <= 0 {
			pullers = 2
		}
		for i := 0; i < pullers; i++ {
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.runPubSubPullLoop()
			}()
		}
	}
	return s, nil
}

// Close cancels background loops and waits for goroutines to finish.
func (s *Server) Close() {
	s.cancel()
	s.wg.Wait()
}

// ServeHTTP dispatches all infer-gateway endpoints.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	switch {
	case (path == "/healthz" || path == "/readyz") && r.Method == http.MethodGet:
		s.handleHealthz(w)
	case path == "/v1/metrics" && r.Method == http.MethodGet:
		s.handleMetrics(w)
	case path == "/v1/signals" && r.Method == http.MethodGet:
		s.handleSignals(w)
	case path == "/v1/models" && r.Method == http.MethodGet:
		s.handleModels(w)
	case path == "/v1/chat/completions" && r.Method == http.MethodPost:
		s.handleChatCompletions(w, r)
	case path == "/v1/inference/background" && r.Method == http.MethodPost:
		s.handleBackgroundInfer(w, r)
	case path == "/v1alpha/config" && r.Method == http.MethodGet:
		s.handleGetConfig(w)
	case path == "/v1alpha/config" && r.Method == http.MethodPost:
		s.handlePostConfig(w, r)
	case path == "/v1alpha/sessions" && r.Method == http.MethodGet:
		s.handleListSessions(w)
	case strings.HasPrefix(path, "/v1/kv/") && strings.HasSuffix(path, "/offload") && r.Method == http.MethodPost:
		sid := extractMiddlePath(r.URL.EscapedPath(), "/v1/kv/", "/offload")
		s.handleKVOffload(w, r, sid)
	case strings.HasPrefix(path, "/v1/kv/") && strings.HasSuffix(path, "/prefetch") && r.Method == http.MethodPost:
		sid := extractMiddlePath(r.URL.EscapedPath(), "/v1/kv/", "/prefetch")
		s.handleKVPrefetch(w, r, sid)
	case strings.HasPrefix(path, "/v1alpha/sessions/") && strings.HasSuffix(path, "/archive") && r.Method == http.MethodPost:
		sid := extractMiddlePath(r.URL.EscapedPath(), "/v1alpha/sessions/", "/archive")
		s.handleKVOffload(w, r, sid)
	case strings.HasPrefix(path, "/v1alpha/sessions/") && strings.HasSuffix(path, "/prefetch") && r.Method == http.MethodPost:
		sid := extractMiddlePath(r.URL.EscapedPath(), "/v1alpha/sessions/", "/prefetch")
		s.handleKVPrefetch(w, r, sid)
	case strings.HasPrefix(path, "/v1/sessions/") && strings.HasSuffix(path, "/state") && r.Method == http.MethodPost:
		sid := extractMiddlePath(r.URL.EscapedPath(), "/v1/sessions/", "/state")
		s.handleSessionState(w, r, sid)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter) {
	s.pendingMu.Lock()
	pendingPubSub := len(s.pending)
	s.pendingMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"service":            "infer-gateway",
		"pubsub_enabled":     s.pubsub != nil,
		"stream_enabled":     s.directStreamURL != "",
		"kv_offload_enabled": s.kvOffloadEnabled.Load(),
		"queue_depth":        s.inFlight.Load(),
		"pending_pubsub":     pendingPubSub,
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter) {
	s.pendingMu.Lock()
	pendingPubSub := len(s.pending)
	s.pendingMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"queue_depth":               s.inFlight.Load(),
		"peak_queue_depth":          s.peakQueueDepth.Load(),
		"pending_pubsub":            pendingPubSub,
		"pubsub_published":          s.pubsubPublished.Load(),
		"pubsub_publish_errors":     s.pubsubPublishErr.Load(),
		"pubsub_results_delivered":  s.pubsubDelivered.Load(),
		"pubsub_pull_errors":        s.pubsubPullErr.Load(),
		"stream_requests":           s.streamRequests.Load(),
		"stream_errors":             s.streamErrors.Load(),
		"frame1_notifications_sent": s.frame1SentCount.Load(),
		"frame1_stateful":           s.frame1StatefulCount.Load(),
		"frame1_stateless":          s.frame1StatelessCount.Load(),
		"frame1_errors":             s.frame1Errors.Load(),
		"callback_errors":           s.callbackErrors.Load(),
		"kv_offload_calls":          s.kvOffloadCalls.Load(),
		"kv_prefetch_calls":         s.kvPrefetchCalls.Load(),
		"kv_prefetch_vllm_ok":       s.kvPrefetchVLLMOK.Load(),
		"kv_prefetch_vllm_err":      s.kvPrefetchVLLMErr.Load(),
		"kv_offload_gated_requests": s.kvOffloadGatedRequests.Load(),
		"kv_offload_enabled":        s.kvOffloadEnabled.Load(),
	})
}

func (s *Server) handleSignals(w http.ResponseWriter) {
	depth := int(s.inFlight.Load())
	peak := int(s.peakQueueDepth.Load())
	recommended := 2
	if depth > 8 {
		recommended = 2 + (depth-8+3)/4
	}
	writeJSON(w, http.StatusOK, AutoscalerSignals{
		InferQueueDepth:        depth,
		PeakInferQueueDepth:    peak,
		RecommendedGPUReplicas: recommended,
	})
}

func (s *Server) handleModels(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data": []map[string]any{
			{
				"id":       s.defaultModel,
				"object":   "model",
				"created":  time.Now().Unix(),
				"owned_by": "llm-d",
			},
		},
	})
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON chat completion request"})
		return
	}
	msgs, ok := parsed["messages"].([]any)
	if !ok || len(msgs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "messages must be a non-empty array"})
		return
	}

	model, _ := parsed["model"].(string)
	model = strings.TrimSpace(model)
	if model == "" {
		model = s.defaultModel
	}
	stream, _ := parsed["stream"].(bool)
	sessionID := firstHeader(r, headerSessionID, headerLegacySessionID, headerHermesSessionID)
	if sessionID == "" {
		sessionID = "default"
	}

	explicitMode := strings.TrimSpace(r.Header.Get("X-Dispatch-Mode"))
	var meta map[string]string
	if explicitMode != "" {
		meta = map[string]string{"dispatch_mode": explicitMode}
	}
	dispatchMode, err := s.selectDispatchMode(AsyncInferRequest{Metadata: meta})
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}

	preparedPayload, gated := s.prepareInferencePayload(raw, model)
	if gated {
		s.kvOffloadGatedRequests.Add(1)
	}
	inTok, prefTok, appTok, outTok := estimateTokenHints(AsyncInferRequest{}, preparedPayload)
	curDepth := int(s.inFlight.Load())
	est := s.estimator.PredictLLM(inTok, prefTok, appTok, outTok, curDepth)

	w.Header().Set(headerLLMWaitEstimate, fmt.Sprintf("%.2f", est.EstimatedMs))

	if dispatchMode == "pubsub" {
		s.syncPubSubChatCompletion(w, r, sessionID, model, parsed, preparedPayload)
		return
	}
	s.syncDirectChatCompletion(w, r, sessionID, stream, preparedPayload)
}

func (s *Server) syncDirectChatCompletion(w http.ResponseWriter, r *http.Request, sessionID string, stream bool, preparedPayload []byte) {
	depth := s.inFlight.Add(1)
	updatePeak(&s.peakQueueDepth, depth)
	s.streamRequests.Add(1)
	defer s.inFlight.Add(-1)

	w.Header().Set(headerLLMQueueDepth, strconv.FormatInt(depth, 10))

	ctx, cancel := context.WithTimeout(r.Context(), s.requestTimeout)
	defer cancel()

	targetURL := s.directStreamURL + "/v1/chat/completions"
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(preparedPayload))
	if err != nil {
		s.streamErrors.Add(1)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	if stream {
		upReq.Header.Set("Accept", "text/event-stream")
	}
	upReq.Header.Set(headerSessionID, sessionID)
	upReq.Header.Set(headerLegacySessionID, sessionID)
	upReq.Header.Set(headerHermesSessionID, sessionID)
	upReq.Header.Set(headerInferenceObj, "premium-traffic")

	upResp, err := s.streamClient.Do(upReq)
	if err != nil {
		s.streamErrors.Add(1)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("upstream %s failed: %v", targetURL, err)})
		return
	}
	defer upResp.Body.Close()

	ct := upResp.Header.Get("Content-Type")
	if upResp.StatusCode >= 200 && upResp.StatusCode < 300 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "text/event-stream") {
		flusher, ok := w.(http.Flusher)
		if !ok {
			s.streamErrors.Add(1)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported by HTTP response writer"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(upResp.StatusCode)

		scanner := bufio.NewScanner(upResp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			_, _ = fmt.Fprintf(w, "%s\n", scanner.Text())
			flusher.Flush()
		}
		if err := scanner.Err(); err != nil {
			s.streamErrors.Add(1)
		}
		return
	}

	respBody, err := io.ReadAll(io.LimitReader(upResp.Body, s.maxBodyBytes))
	if err != nil {
		s.streamErrors.Add(1)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("read upstream response: %v", err)})
		return
	}
	if upResp.StatusCode >= 200 && upResp.StatusCode < 300 {
		s.recordSessionPrefix(sessionID, preparedPayload, respBody)
	} else {
		s.streamErrors.Add(1)
	}
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(upResp.StatusCode)
	_, _ = w.Write(respBody)
}

func (s *Server) syncPubSubChatCompletion(w http.ResponseWriter, r *http.Request, sessionID, model string, parsed map[string]any, preparedPayload []byte) {
	// llm-d-async Pub/Sub workers expect non-streaming payloads.
	var psPayload []byte
	var psMap map[string]any
	if err := json.Unmarshal(preparedPayload, &psMap); err == nil && psMap != nil {
		delete(psMap, "stream")
		delete(psMap, "stream_options")
		if encoded, err := json.Marshal(psMap); err == nil {
			psPayload = encoded
		}
	}
	if len(psPayload) == 0 {
		psPayload = preparedPayload
	}

	var randBuf [6]byte
	if _, err := rand.Read(randBuf[:]); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	reqID := "sync-" + hex.EncodeToString(randBuf[:])
	resultCh := make(chan ResultMessage, 1)

	depth := s.inFlight.Add(1)
	updatePeak(&s.peakQueueDepth, depth)
	w.Header().Set(headerLLMQueueDepth, strconv.FormatInt(depth, 10))

	req := AsyncInferRequest{
		RequestID: reqID,
		SessionID: sessionID,
		Model:     model,
		Endpoint:  "/v1/chat/completions",
		Metadata:  map[string]string{"dispatch_mode": "pubsub", "source": "infer-gateway-sync"},
	}
	if err := s.enqueuePubSub(r.Context(), req, psPayload, resultCh); err != nil {
		s.inFlight.Add(-1)
		s.pubsubPublishErr.Add(1)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	s.pubsubPublished.Add(1)

	ctx, cancel := context.WithTimeout(r.Context(), s.requestTimeout)
	defer cancel()
	select {
	case res := <-resultCh:
		status := res.StatusCode
		if status <= 0 {
			status = http.StatusBadGateway
		}
		if res.ErrorMessage != "" && strings.TrimSpace(res.Payload) == "" {
			writeJSON(w, status, map[string]string{"error": res.ErrorMessage})
			return
		}
		if res.ContentType != "" {
			w.Header().Set("Content-Type", res.ContentType)
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, res.Payload)
	case <-ctx.Done():
		s.pendingMu.Lock()
		if _, exists := s.pending[reqID]; exists {
			delete(s.pending, reqID)
			s.inFlight.Add(-1)
		}
		s.pendingMu.Unlock()
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": fmt.Sprintf("timed out waiting for pubsub result %s", reqID)})
	}
}

func (s *Server) handleGetConfig(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{
		"kv_offload_enabled": s.kvOffloadEnabled.Load(),
		"pubsub_enabled":     s.pubsub != nil,
		"stream_enabled":     s.directStreamURL != "",
	})
}

func (s *Server) handlePostConfig(w http.ResponseWriter, r *http.Request) {
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var patch struct {
		KVOffloadEnabled *bool `json:"kv_offload_enabled"`
	}
	if err := json.Unmarshal(raw, &patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}
	if patch.KVOffloadEnabled != nil {
		s.kvOffloadEnabled.Store(*patch.KVOffloadEnabled)
	}
	s.handleGetConfig(w)
}

func (s *Server) handleBackgroundInfer(w http.ResponseWriter, r *http.Request) {
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var req AsyncInferRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}
	req.RequestID = strings.TrimSpace(req.RequestID)
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.SessionID == "" {
		req.SessionID = firstHeader(r, headerSessionID, headerLegacySessionID)
	}
	req.CallbackURL = strings.TrimSpace(req.CallbackURL)
	req.Frame1CallbackURL = strings.TrimSpace(req.Frame1CallbackURL)
	if req.RequestID == "" || req.SessionID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "request_id and session_id are required"})
		return
	}
	if err := validateHTTPURL(req.CallbackURL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid callback_url: %v", err)})
		return
	}
	if req.Frame1CallbackURL != "" {
		if err := validateHTTPURL(req.Frame1CallbackURL); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid frame1_callback_url: %v", err)})
			return
		}
	}
	if len(bytes.TrimSpace(req.Payload)) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payload is required"})
		return
	}

	dispatchMode, err := s.selectDispatchMode(req)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}

	preparedPayload, gated := s.prepareInferencePayload(req.Payload, req.Model)
	if gated {
		s.kvOffloadGatedRequests.Add(1)
	}

	inTok, prefTok, appTok, outTok := estimateTokenHints(req, preparedPayload)
	curDepth := int(s.inFlight.Load())
	est := s.estimator.PredictLLM(inTok, prefTok, appTok, outTok, curDepth)

	depth := s.inFlight.Add(1)
	updatePeak(&s.peakQueueDepth, depth)

	if dispatchMode == "pubsub" {
		if err := s.enqueuePubSub(r.Context(), req, preparedPayload, nil); err != nil {
			s.inFlight.Add(-1)
			s.pubsubPublishErr.Add(1)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		s.pubsubPublished.Add(1)
	} else {
		s.streamRequests.Add(1)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.inFlight.Add(-1)
			s.executeDirectStream(req, preparedPayload)
		}()
	}

	w.Header().Set(headerLLMWaitEstimate, fmt.Sprintf("%.2f", est.EstimatedMs))
	w.Header().Set(headerLLMQueueDepth, strconv.FormatInt(depth, 10))
	writeJSON(w, http.StatusAccepted, map[string]any{
		"accepted":         true,
		"request_id":       req.RequestID,
		"session_id":       req.SessionID,
		"dispatch_mode":    dispatchMode,
		"wait_estimate_ms": est.EstimatedMs,
		"queue_depth":      depth,
	})
}

func (s *Server) selectDispatchMode(req AsyncInferRequest) (string, error) {
	explicit := ""
	if req.Metadata != nil {
		explicit = strings.ToLower(strings.TrimSpace(req.Metadata["dispatch_mode"]))
	}
	switch explicit {
	case "pubsub":
		if s.pubsub == nil {
			return "", errors.New("dispatch_mode=pubsub requested but GCP Pub/Sub is not configured")
		}
		return "pubsub", nil
	case "direct-stream", "stream":
		if s.directStreamURL == "" {
			return "", errors.New("dispatch_mode=direct-stream requested but --direct-stream-url is not configured")
		}
		return "direct-stream", nil
	}

	// When Frame-1 early notification is requested (O2 enabled in Part 2),
	// stream SSE directly from agent-substrate-epp so real delta.tool_calls
	// chunks trigger immediate actor prewarm while decode continues.
	if req.Frame1CallbackURL != "" && s.directStreamURL != "" {
		return "direct-stream", nil
	}
	if s.pubsub != nil {
		return "pubsub", nil
	}
	if s.directStreamURL != "" {
		return "direct-stream", nil
	}
	return "", errors.New("no inference backend configured")
}

func (s *Server) enqueuePubSub(ctx context.Context, req AsyncInferRequest, preparedPayload []byte, resultCh chan ResultMessage) error {
	endpoint := strings.TrimSpace(req.Endpoint)
	if endpoint == "" {
		endpoint = "/v1/chat/completions"
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = s.defaultModel
	}
	now := time.Now()
	pbReq := PubSubRequest{
		ID:       req.RequestID,
		Created:  now.Unix(),
		Deadline: now.Add(s.requestTimeout).Unix(),
		Payload:  json.RawMessage(preparedPayload),
		Metadata: req.Metadata,
		Headers: map[string]string{
			headerSessionID:       req.SessionID,
			headerLegacySessionID: req.SessionID,
			headerHermesSessionID: req.SessionID,
			headerInferenceObj:    "premium-traffic",
		},
		Endpoint: endpoint,
		Model:    model,
	}

	s.pendingMu.Lock()
	s.pending[req.RequestID] = &pendingPubSubReq{
		RequestID:   req.RequestID,
		SessionID:   req.SessionID,
		CallbackURL: req.CallbackURL,
		ResultCh:    resultCh,
		ReqPayload:  append([]byte(nil), preparedPayload...),
		CreatedAt:   now,
	}
	s.pendingMu.Unlock()

	attrs := map[string]string{
		"request_id": req.RequestID,
		"session_id": req.SessionID,
	}
	pubCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := s.pubsub.PublishRequest(pubCtx, pbReq, attrs); err != nil {
		s.pendingMu.Lock()
		delete(s.pending, req.RequestID)
		s.pendingMu.Unlock()
		return err
	}
	return nil
}

func (s *Server) runPubSubPullLoop() {
	backoff := 200 * time.Millisecond
	for {
		if s.ctx.Err() != nil {
			return
		}
		pullCtx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
		msgs, err := s.pubsub.PullResults(pullCtx, 16)
		cancel()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			s.pubsubPullErr.Add(1)
			if !sleepContext(s.ctx, backoff) {
				return
			}
			backoff = minDuration(backoff*2, 5*time.Second)
			continue
		}
		backoff = 200 * time.Millisecond
		if len(msgs) == 0 {
			continue
		}

		var ackIDs []string
		for _, m := range msgs {
			if s.handlePulledResult(m) {
				ackIDs = append(ackIDs, m.AckID)
			}
		}
		if len(ackIDs) > 0 {
			ackCtx, ackCancel := context.WithTimeout(s.ctx, 10*time.Second)
			_ = s.pubsub.Ack(ackCtx, ackIDs)
			ackCancel()
		}
	}
}

func (s *Server) handlePulledResult(m receivedPubSubMessage) bool {
	wireBytes, err := base64.StdEncoding.DecodeString(m.Message.Data)
	if err != nil {
		return true // malformed message; ack to avoid infinite poison loop
	}
	var res ResultMessage
	if err := json.Unmarshal(wireBytes, &res); err != nil || strings.TrimSpace(res.ID) == "" {
		return true
	}

	s.pendingMu.Lock()
	pending, ok := s.pending[res.ID]
	s.pendingMu.Unlock()
	if !ok {
		// Stale message from an earlier pod lifecycle or timed-out request.
		return true
	}

	if res.StatusCode >= 200 && res.StatusCode < 300 && res.Payload != "" {
		s.recordSessionPrefix(pending.SessionID, pending.ReqPayload, []byte(res.Payload))
	}

	if pending.ResultCh != nil {
		select {
		case pending.ResultCh <- res:
		default:
		}
		s.pendingMu.Lock()
		if cur, exists := s.pending[res.ID]; exists && cur == pending {
			delete(s.pending, res.ID)
			s.inFlight.Add(-1)
		}
		s.pendingMu.Unlock()
		s.pubsubDelivered.Add(1)
		return true
	}

	env := PubSubPushEnvelope{
		Message:      m.Message,
		Subscription: s.pubsub.SubscriptionPath(),
	}
	if err := s.postEnvelopeWithRetry(s.ctx, pending.CallbackURL, env); err != nil {
		s.callbackErrors.Add(1)
		// Do not ack on transient callback delivery failure unless expired.
		if time.Since(pending.CreatedAt) > s.requestTimeout {
			s.pendingMu.Lock()
			if cur, exists := s.pending[res.ID]; exists && cur == pending {
				delete(s.pending, res.ID)
				s.inFlight.Add(-1)
			}
			s.pendingMu.Unlock()
			return true
		}
		return false
	}

	s.pendingMu.Lock()
	if cur, exists := s.pending[res.ID]; exists && cur == pending {
		delete(s.pending, res.ID)
		s.inFlight.Add(-1)
	}
	s.pendingMu.Unlock()
	s.pubsubDelivered.Add(1)
	return true
}

func (s *Server) postEnvelopeWithRetry(ctx context.Context, callbackURL string, env PubSubPushEnvelope) error {
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	backoff := 100 * time.Millisecond
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		cbCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		req, err := http.NewRequestWithContext(cbCtx, http.MethodPost, callbackURL, bytes.NewReader(raw))
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.httpClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
			_ = resp.Body.Close()
			cancel()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}
			lastErr = fmt.Errorf("callback %s HTTP %d", callbackURL, resp.StatusCode)
			if resp.StatusCode >= 400 && resp.StatusCode < 500 {
				return lastErr
			}
		} else {
			cancel()
			lastErr = err
		}
		if !sleepContext(ctx, backoff) {
			return lastErr
		}
		backoff *= 2
	}
	return lastErr
}

// prepareInferencePayload strips stream=true when publishing to llm-d-async
// non-streaming workers and applies vLLM OffloadingConnector kv_transfer_params
// gating when kv_offload_enabled is false (Baseline / O1-only arms).
func (s *Server) prepareInferencePayload(rawPayload json.RawMessage, fallbackModel string) ([]byte, bool) {
	var m map[string]any
	if err := json.Unmarshal(rawPayload, &m); err != nil || m == nil {
		return rawPayload, false
	}
	if _, hasModel := m["model"]; !hasModel && fallbackModel != "" {
		m["model"] = fallbackModel
	}
	gated := false
	if !s.kvOffloadEnabled.Load() {
		m["kv_transfer_params"] = map[string]any{
			"max_offload_tokens": 0,
			"max_load_tokens":    0,
		}
		gated = true
	}
	encoded, err := json.Marshal(m)
	if err != nil {
		return rawPayload, false
	}
	return encoded, gated
}

func (s *Server) handleKVOffload(w http.ResponseWriter, r *http.Request, sessionID string) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id is required"})
		return
	}
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var body struct {
		TargetTier string `json:"target_tier"`
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &body)
	}
	tier := strings.ToUpper(strings.TrimSpace(body.TargetTier))
	if tier == "" {
		tier = "DRAM"
	}

	s.kvOffloadCalls.Add(1)
	s.kvMu.Lock()
	s.sessionKVTiers[sid] = tier
	_, hasPrefix := s.sessionPrefixes[sid]
	s.kvMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"session_id":        sid,
		"kv_tier":           tier,
		"has_cached_prefix": hasPrefix,
	})
}

func (s *Server) handleKVPrefetch(w http.ResponseWriter, r *http.Request, sessionID string) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id is required"})
		return
	}
	_, _ = readBoundedBody(r, s.maxBodyBytes)
	s.kvPrefetchCalls.Add(1)

	s.kvMu.Lock()
	prefix, hasPrefix := s.sessionPrefixes[sid]
	s.kvMu.Unlock()

	if !hasPrefix || len(prefix.Messages) == 0 || s.directStreamURL == "" {
		s.kvMu.Lock()
		s.sessionKVTiers[sid] = "HBM"
		s.kvMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"session_id":       sid,
			"kv_tier":          "HBM",
			"prewarm_executed": false,
			"reason":           "no_cached_prefix_yet",
		})
		return
	}

	// Issue a real max_tokens=1 chat completion carrying the session's cached
	// conversation prefix so vLLM's OffloadingConnector reloads CPU-DRAM KV
	// blocks into GPU HBM before the next LLM turn arrives.
	prewarmPayload := map[string]any{
		"model":       prefix.Model,
		"messages":    prefix.Messages,
		"max_tokens":  1,
		"temperature": 0,
		"stream":      false,
	}
	if len(prefix.Tools) > 0 {
		prewarmPayload["tools"] = prefix.Tools
	}
	rawPrewarm, err := json.Marshal(prewarmPayload)
	if err != nil {
		s.kvPrefetchVLLMErr.Add(1)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	t0 := time.Now()
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, s.directStreamURL+"/v1/chat/completions", bytes.NewReader(rawPrewarm))
	if err != nil {
		s.kvPrefetchVLLMErr.Add(1)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set(headerSessionID, sid)
	upReq.Header.Set(headerLegacySessionID, sid)
	upReq.Header.Set(headerHermesSessionID, sid)
	upReq.Header.Set(headerCPOKVPrefetch, "true")
	upReq.Header.Set(headerInferenceObj, "premium-traffic")

	upResp, err := s.httpClient.Do(upReq)
	if err != nil {
		s.kvPrefetchVLLMErr.Add(1)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("vLLM KV prefetch failed: %v", err)})
		return
	}
	defer upResp.Body.Close()
	upBody, _ := io.ReadAll(io.LimitReader(upResp.Body, s.maxBodyBytes))
	elapsedMs := round2(float64(time.Since(t0).Microseconds()) / 1000.0)
	if upResp.StatusCode >= 400 {
		s.kvPrefetchVLLMErr.Add(1)
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error": fmt.Sprintf("vLLM KV prefetch HTTP %d: %s", upResp.StatusCode, strings.TrimSpace(string(upBody))),
		})
		return
	}

	s.kvPrefetchVLLMOK.Add(1)
	s.kvMu.Lock()
	s.sessionKVTiers[sid] = "HBM"
	s.kvMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"session_id":       sid,
		"kv_tier":          "HBM",
		"prewarm_executed": true,
		"elapsed_ms":       elapsedMs,
	})
}

func (s *Server) handleListSessions(w http.ResponseWriter) {
	s.kvMu.Lock()
	sessions := make([]map[string]any, 0, len(s.sessionKVTiers))
	for sid, tier := range s.sessionKVTiers {
		state := "active"
		if tier == "G3" {
			state = "archived"
		}
		sessions = append(sessions, map[string]any{
			"session_id": sid,
			"kv_tier":    tier,
			"state":      state,
		})
	}
	s.kvMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) handleSessionState(w http.ResponseWriter, r *http.Request, sessionID string) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id is required"})
		return
	}
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var req struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}
	switch strings.ToLower(strings.TrimSpace(req.State)) {
	case "open":
		s.kvMu.Lock()
		s.sessionKVTiers[sid] = "HBM"
		s.kvMu.Unlock()
	case "idle", "archive":
		s.kvMu.Lock()
		s.sessionKVTiers[sid] = "G3"
		s.kvMu.Unlock()
	case "delete":
		s.kvMu.Lock()
		delete(s.sessionKVTiers, sid)
		delete(s.sessionPrefixes, sid)
		s.kvMu.Unlock()
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid session state %q", req.State)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": sid,
		"state":      req.State,
	})
}

func (s *Server) recordSessionPrefix(sessionID string, reqBody, respBody []byte) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	var parsedReq struct {
		Model    string            `json:"model"`
		Messages []json.RawMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
	}
	if err := json.Unmarshal(reqBody, &parsedReq); err != nil || len(parsedReq.Messages) == 0 {
		return
	}
	msgs := make([]json.RawMessage, len(parsedReq.Messages))
	copy(msgs, parsedReq.Messages)

	var parsedResp struct {
		Model   string `json:"model"`
		Choices []struct {
			Message json.RawMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBody, &parsedResp); err == nil {
		if parsedReq.Model == "" && parsedResp.Model != "" {
			parsedReq.Model = parsedResp.Model
		}
		if len(parsedResp.Choices) > 0 && len(bytes.TrimSpace(parsedResp.Choices[0].Message)) > 0 {
			msgs = append(msgs, parsedResp.Choices[0].Message)
		}
	}
	if strings.TrimSpace(parsedReq.Model) == "" {
		parsedReq.Model = s.defaultModel
	}

	s.kvMu.Lock()
	defer s.kvMu.Unlock()
	if _, exists := s.sessionPrefixes[sessionID]; !exists && len(s.sessionPrefixes) >= maxCachedPrefixes {
		var oldestID string
		var oldestAt time.Time
		for k, v := range s.sessionPrefixes {
			if oldestID == "" || v.UpdatedAt.Before(oldestAt) {
				oldestID = k
				oldestAt = v.UpdatedAt
			}
		}
		if oldestID != "" {
			delete(s.sessionPrefixes, oldestID)
		}
	}
	s.sessionPrefixes[sessionID] = cachedSessionPrefix{
		Model:     parsedReq.Model,
		Messages:  msgs,
		Tools:     parsedReq.Tools,
		UpdatedAt: time.Now(),
	}
	s.sessionKVTiers[sessionID] = "HBM"
}

func estimateTokenHints(req AsyncInferRequest, payload []byte) (inTok, prefTok, appTok, outTok int) {
	inTok = req.InputTokensTotal
	prefTok = req.PrefixTokens
	appTok = req.NewlyAppendTokens
	outTok = req.EstOutputTokens
	if inTok == 0 && len(payload) > 0 {
		inTok = len(payload) / 4
		if inTok < 32 {
			inTok = 32
		}
	}
	if outTok == 0 {
		var parsed struct {
			MaxTokens int `json:"max_tokens"`
		}
		if json.Unmarshal(payload, &parsed) == nil && parsed.MaxTokens > 0 {
			outTok = parsed.MaxTokens / 2
			if outTok < 64 {
				outTok = 64
			}
		} else {
			outTok = 128
		}
	}
	return inTok, prefTok, appTok, outTok
}

func extractMiddlePath(escapedPath, prefix, suffix string) string {
	trimmed := strings.TrimSuffix(escapedPath, "/")
	mid := strings.TrimPrefix(trimmed, prefix)
	mid = strings.TrimSuffix(mid, suffix)
	if unescaped, err := url.PathUnescape(mid); err == nil {
		return strings.TrimSpace(unescaped)
	}
	return strings.TrimSpace(mid)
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

func firstHeader(r *http.Request, names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(r.Header.Get(n)); v != "" {
			return v
		}
	}
	return ""
}

func updatePeak(peak *atomic.Int64, val int64) {
	for {
		cur := peak.Load()
		if val <= cur {
			return
		}
		if peak.CompareAndSwap(cur, val) {
			return
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
