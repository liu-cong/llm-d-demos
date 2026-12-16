// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeActorEnsurer struct {
	mu      sync.Mutex
	created []string
}

func (f *fakeActorEnsurer) EnsureActor(_ context.Context, atespace, template, actorName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, atespace+"/"+actorName+":"+template)
	return nil
}

func (f *fakeActorEnsurer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.created)
}

func newTestStack(t *testing.T, failInfer bool) (*httptest.Server, *fakeActorEnsurer, *atomic.Int32, *sync.Map) {
	t.Helper()

	var inferCalls atomic.Int32
	var seenHeaders sync.Map

	var gatewayTS *httptest.Server

	inferTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/inference/background" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			RequestID   string            `json:"request_id"`
			SessionID   string            `json:"session_id"`
			CallbackURL string            `json:"callback_url"`
			Metadata    map[string]string `json:"metadata"`
		}
		_ = json.Unmarshal(body, &req)
		seenHeaders.Store("infer_session", r.Header.Get(headerAgentSessionID))
		seenHeaders.Store("infer_actor", r.Header.Get(headerTargetActor))
		seenHeaders.Store("dispatch_mode", req.Metadata["dispatch_mode"])

		if failInfer {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "infer-gateway unavailable"})
			return
		}

		callNum := inferCalls.Add(1)
		writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true, "request_id": req.RequestID})

		go func() {
			var llmResp map[string]any
			if callNum%2 == 1 {
				llmResp = map[string]any{
					"id":    "cmpl-1",
					"model": "Qwen/Qwen3-32B",
					"choices": []map[string]any{
						{
							"index": 0,
							"message": map[string]any{
								"role": "assistant",
								"tool_calls": []map[string]any{
									{
										"id":   "call_bash_1",
										"type": "function",
										"function": map[string]any{
											"name":      "Bash",
											"arguments": `{"command":"uname -a && hostname"}`,
										},
									},
								},
							},
							"finish_reason": "tool_calls",
						},
					},
					"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 15, "total_tokens": 65},
				}
			} else {
				llmResp = map[string]any{
					"id":    "cmpl-2",
					"model": "Qwen/Qwen3-32B",
					"choices": []map[string]any{
						{
							"index": 0,
							"message": map[string]any{
								"role":    "assistant",
								"content": "<think>checking output</think>Kernel is Linux gvisor-4.4 on host topo2-actor.",
							},
							"finish_reason": "stop",
						},
					},
					"usage": map[string]any{"prompt_tokens": 80, "completion_tokens": 20, "total_tokens": 100},
				}
			}

			innerPayload, _ := json.Marshal(llmResp)
			resultMsg, _ := json.Marshal(map[string]any{
				"id":          req.RequestID,
				"status_code": 200,
				"payload":     string(innerPayload),
			})
			envelope, _ := json.Marshal(map[string]any{
				"message": map[string]any{
					"data": base64.StdEncoding.EncodeToString(resultMsg),
				},
			})
			resp, err := http.Post(req.CallbackURL, "application/json", bytes.NewReader(envelope))
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
	}))
	t.Cleanup(inferTS.Close)

	toolTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tools/execute" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			RequestID   string `json:"request_id"`
			SessionID   string `json:"session_id"`
			ActorID     string `json:"actor_id"`
			ToolName    string `json:"tool_name"`
			CallbackURL string `json:"callback_url"`
		}
		_ = json.Unmarshal(body, &req)
		seenHeaders.Store("tool_session", r.Header.Get(headerAgentSessionID))
		seenHeaders.Store("tool_actor", r.Header.Get(headerTargetActor))

		writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true, "request_id": req.RequestID})
		go func() {
			resBytes, _ := json.Marshal(toolExecResult{
				RequestID:      req.RequestID,
				SessionID:      req.SessionID,
				ActorID:        req.ActorID,
				ToolName:       req.ToolName,
				RouteTarget:    "gvisor-actor",
				Stateful:       true,
				ExecDurationMs: 12.5,
				WakeWaitMs:     3.2,
				Output:         "Linux gvisor-4.4 x86_64\ntopo2-actor\n",
			})
			resp, err := http.Post(req.CallbackURL, "application/json", bytes.NewReader(resBytes))
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
	}))
	t.Cleanup(toolTS.Close)

	ensurer := &fakeActorEnsurer{}
	srv, err := NewServer(Config{
		InferURL:      inferTS.URL,
		ToolURL:       toolTS.URL,
		SelfURL:       "http://127.0.0.1:1", // replaced right after httptest starts
		PublicURL:     "http://topo2-chat-gateway.topo2-agent.svc:8080",
		Atespace:      "topo2-agent",
		ActorTemplate: "topo2-exec-actor",
		TurnTimeout:   5 * time.Second,
		ActorEnsurer:  ensurer,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	gatewayTS = httptest.NewServer(srv)
	srv.selfURL = gatewayTS.URL
	t.Cleanup(func() {
		gatewayTS.Close()
		srv.Close()
	})
	return gatewayTS, ensurer, &inferCalls, &seenHeaders
}

func TestModelsAndChatCompletionsSyncAndStream(t *testing.T) {
	gw, ensurer, _, seen := newTestStack(t, false)

	// 1. GET /v1/models
	resp, err := http.Get(gw.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var modelsResp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&modelsResp); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	if len(modelsResp.Data) != 2 || modelsResp.Data[0].ID != modelGVisor || modelsResp.Data[1].ID != modelAsync {
		t.Fatalf("unexpected models: %+v", modelsResp.Data)
	}

	// 2. Non-streaming POST /v1/chat/completions with X-Session-Id
	payload := `{"model":"topo2-qwen3-32b-gvisor","stream":false,"messages":[{"role":"user","content":"Run uname -a && hostname"}]}`
	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Id", "conv-abc-123")
	chatResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	defer chatResp.Body.Close()
	if chatResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(chatResp.Body)
		t.Fatalf("expected 200, got %d: %s", chatResp.StatusCode, b)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(chatResp.Body).Decode(&parsed); err != nil {
		t.Fatalf("decode chat response: %v", err)
	}
	content := parsed.Choices[0].Message.Content
	if !strings.Contains(content, "Tool: `Bash`") || !strings.Contains(content, "Kernel is Linux gvisor-4.4") {
		t.Fatalf("unexpected content: %q", content)
	}
	if strings.Contains(content, "<think>") {
		t.Fatalf("expected <think> tag to be stripped, got: %q", content)
	}
	if ensurer.count() != 1 {
		t.Fatalf("expected actor created once, got %d", ensurer.count())
	}
	expectedActor := "topo2-agent/" + deriveActorName("conv-abc-123")
	if v, _ := seen.Load("infer_actor"); v != expectedActor {
		t.Fatalf("expected infer_actor=%s, got %v", expectedActor, v)
	}
	if v, _ := seen.Load("tool_actor"); v != expectedActor {
		t.Fatalf("expected tool_actor=%s, got %v", expectedActor, v)
	}
	if v, _ := seen.Load("dispatch_mode"); v != "direct-stream" {
		t.Fatalf("expected dispatch_mode=direct-stream, got %v", v)
	}

	// 3. Streaming POST /v1/chat/completions with same session ID & async model
	streamPayload := `{"model":"topo2-qwen3-32b-async","stream":true,"messages":[{"role":"user","content":"Run again"}]}`
	sReq, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(streamPayload))
	sReq.Header.Set("Content-Type", "application/json")
	sReq.Header.Set("X-Session-Id", "conv-abc-123")
	sResp, err := http.DefaultClient.Do(sReq)
	if err != nil {
		t.Fatalf("streaming POST failed: %v", err)
	}
	defer sResp.Body.Close()
	streamRaw, _ := io.ReadAll(sResp.Body)
	streamText := string(streamRaw)
	if !strings.Contains(streamText, "Tool: `Bash`") || !strings.Contains(streamText, "data: [DONE]") {
		t.Fatalf("unexpected SSE stream: %s", streamText)
	}
	// Same session should NOT recreate the actor.
	if ensurer.count() != 1 {
		t.Fatalf("expected actor cache hit (count=1), got %d", ensurer.count())
	}
	if v, _ := seen.Load("dispatch_mode"); v != "pubsub" {
		t.Fatalf("expected dispatch_mode=pubsub for async model, got %v", v)
	}
}

func TestA2AAgentCardAndRPC(t *testing.T) {
	gw, _, _, _ := newTestStack(t, false)

	// AgentCard
	cardResp, err := http.Get(gw.URL + "/.well-known/agent.json")
	if err != nil {
		t.Fatalf("GET agent.json: %v", err)
	}
	defer cardResp.Body.Close()
	if cardResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for agent.json, got %d", cardResp.StatusCode)
	}
	var card map[string]any
	if err := json.NewDecoder(cardResp.Body).Decode(&card); err != nil {
		t.Fatalf("decode agent card: %v", err)
	}
	if card["name"] != "topo2-coding-agent" {
		t.Fatalf("unexpected agent card name: %v", card["name"])
	}

	// message/send
	rpcBody := `{"jsonrpc":"2.0","id":"req-1","method":"message/send","params":{"contextId":"ctx-kagent-1","message":{"role":"user","parts":[{"kind":"text","text":"Run uname -a"}]}}}`
	rpcResp, err := http.Post(gw.URL+"/", "application/json", strings.NewReader(rpcBody))
	if err != nil {
		t.Fatalf("POST A2A message/send: %v", err)
	}
	defer rpcResp.Body.Close()
	var parsed struct {
		Result a2aTask `json:"result"`
	}
	if err := json.NewDecoder(rpcResp.Body).Decode(&parsed); err != nil {
		t.Fatalf("decode A2A result: %v", err)
	}
	if parsed.Result.Status.State != "completed" || parsed.Result.Status.Message == nil {
		t.Fatalf("unexpected A2A task status: %+v", parsed.Result)
	}
	if !strings.Contains(parsed.Result.Status.Message.Parts[0].Text, "Kernel is Linux gvisor-4.4") {
		t.Fatalf("unexpected A2A text: %q", parsed.Result.Status.Message.Parts[0].Text)
	}

	// message/stream
	streamRPC := `{"jsonrpc":"2.0","id":"req-2","method":"message/stream","params":{"contextId":"ctx-kagent-1","message":{"role":"user","parts":[{"kind":"text","text":"Run uname -a"}]}}}`
	sResp, err := http.Post(gw.URL+"/", "application/json", strings.NewReader(streamRPC))
	if err != nil {
		t.Fatalf("POST A2A message/stream: %v", err)
	}
	defer sResp.Body.Close()
	raw, _ := io.ReadAll(sResp.Body)
	if !strings.Contains(string(raw), `"state":"completed"`) || !strings.Contains(string(raw), `"final":true`) {
		t.Fatalf("unexpected A2A stream output: %s", string(raw))
	}
}

func TestHardFailureWhenInferGatewayUnavailable(t *testing.T) {
	gw, _, _, _ := newTestStack(t, true)
	payload := `{"model":"topo2-qwen3-32b-gvisor","stream":false,"messages":[{"role":"user","content":"hello"}]}`
	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("POST failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 hard error when infer-gateway fails, got %d", resp.StatusCode)
	}
}

func TestSyncToolExecuteAndEnsureActor(t *testing.T) {
	gw, ensurer, _, _ := newTestStack(t, false)

	// 1. Ensure actor happy path
	ensResp, err := http.Post(gw.URL+"/v1/actors/ensure", "application/json", strings.NewReader(`{"session_id":"local-dev-1"}`))
	if err != nil {
		t.Fatalf("POST /v1/actors/ensure: %v", err)
	}
	defer ensResp.Body.Close()
	if ensResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(ensResp.Body)
		t.Fatalf("expected 200 for ensure actor, got %d: %s", ensResp.StatusCode, string(raw))
	}
	var ensOut map[string]any
	if err := json.NewDecoder(ensResp.Body).Decode(&ensOut); err != nil {
		t.Fatalf("decode ensure output: %v", err)
	}
	actorID, _ := ensOut["actor_id"].(string)
	if !strings.HasPrefix(actorID, "topo2-agent/agent-") {
		t.Fatalf("unexpected actor_id: %q", actorID)
	}

	// 2. Reject cross-atespace actor boundary violation
	badActorResp, err := http.Post(gw.URL+"/v1/actors/ensure", "application/json", strings.NewReader(`{"session_id":"local-dev-1","actor_id":"other-ns/agent-evil"}`))
	if err != nil {
		t.Fatalf("POST /v1/actors/ensure bad atespace: %v", err)
	}
	defer badActorResp.Body.Close()
	if badActorResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on cross-atespace actor, got %d", badActorResp.StatusCode)
	}

	// 3. Stateful tool alias run_sandbox_shell -> Bash via tool-executor
	toolResp, err := http.Post(gw.URL+"/v1/tools/execute", "application/json", strings.NewReader(`{"session_id":"local-dev-1","tool_name":"run_sandbox_shell","args":{"command":"uname -a"}}`))
	if err != nil {
		t.Fatalf("POST /v1/tools/execute stateful: %v", err)
	}
	defer toolResp.Body.Close()
	if toolResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(toolResp.Body)
		t.Fatalf("expected 200 for sync tool execute, got %d: %s", toolResp.StatusCode, string(raw))
	}
	var res toolExecResult
	if err := json.NewDecoder(toolResp.Body).Decode(&res); err != nil {
		t.Fatalf("decode toolExecResult: %v", err)
	}
	if res.ToolName != "Bash" || !strings.Contains(res.Output, "Linux gvisor-4.4") {
		t.Fatalf("unexpected stateful tool result: %+v", res)
	}

	// 4. Stateless tool alias web_search_stateless -> WebSearch skips actor creation for new session
	beforeCount := ensurer.count()
	slResp, err := http.Post(gw.URL+"/v1/tools/execute", "application/json", strings.NewReader(`{"session_id":"local-stateless-only","tool_name":"web_search_stateless","args":{"query":"llm-d topology 2"}}`))
	if err != nil {
		t.Fatalf("POST /v1/tools/execute stateless: %v", err)
	}
	defer slResp.Body.Close()
	if slResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(slResp.Body)
		t.Fatalf("expected 200 for stateless tool execute, got %d: %s", slResp.StatusCode, string(raw))
	}
	if ensurer.count() != beforeCount {
		t.Fatalf("stateless tool unexpectedly called EnsureActor: before=%d after=%d", beforeCount, ensurer.count())
	}

	// 5. Invalid args_json rejected with 400
	badArgsResp, err := http.Post(gw.URL+"/v1/tools/execute", "application/json", strings.NewReader(`{"session_id":"local-dev-1","tool_name":"Bash","args_json":"not-json"}`))
	if err != nil {
		t.Fatalf("POST /v1/tools/execute bad args: %v", err)
	}
	defer badArgsResp.Body.Close()
	if badArgsResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid args_json, got %d", badArgsResp.StatusCode)
	}
}
