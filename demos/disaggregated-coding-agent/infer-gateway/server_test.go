// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestInferGatewayDirectStreamFrame1AndKVPrefetch(t *testing.T) {
	var (
		prewarmCalls atomic.Int32
		seenGated    atomic.Bool
	)

	// Fake vLLM / agent-substrate-epp SSE endpoint.
	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Header.Get(headerCPOKVPrefetch) == "true" {
			prewarmCalls.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "prewarm-1",
				"choices": []map[string]any{
					{"index": 0, "message": map[string]any{"role": "assistant", "content": "."}, "finish_reason": "length"},
				},
			})
			return
		}
		if _, hasGate := body["kv_transfer_params"]; hasGate {
			seenGated.Store(true)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)

		chunks := []string{
			`{"id":"cmpl-1","model":"Qwen/Qwen3-32B","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":""}}]}}]}`,
			`{"id":"cmpl-1","model":"Qwen/Qwen3-32B","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command\":\"pytest -q\"}"}}]}}]}`,
			`{"id":"cmpl-1","model":"Qwen/Qwen3-32B","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":2048,"completion_tokens":24}}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
			flusher.Flush()
			time.Sleep(15 * time.Millisecond)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer vllmSrv.Close()

	f1Ch := make(chan Frame1Notification, 2)
	cbCh := make(chan PubSubPushEnvelope, 2)
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/frame1":
			var n Frame1Notification
			if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f1Ch <- n
			w.WriteHeader(http.StatusOK)
		case "/infer":
			var env PubSubPushEnvelope
			if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			cbCh <- env
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cbSrv.Close()

	srv, err := NewServer(Config{
		DirectStreamURL:  vllmSrv.URL,
		DefaultModel:     "Qwen/Qwen3-32B",
		KVOffloadEnabled: false, // verify gating injects kv_transfer_params
		RequestTimeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	reqBody, _ := json.Marshal(AsyncInferRequest{
		RequestID:         "req-stream-1",
		SessionID:         "sess-stream-1",
		TurnIndex:         1,
		Model:             "Qwen/Qwen3-32B",
		InputTokensTotal:  4096,
		EstOutputTokens:   120,
		CallbackURL:       cbSrv.URL + "/infer",
		Frame1CallbackURL: cbSrv.URL + "/frame1",
		Payload:           json.RawMessage(`{"model":"Qwen/Qwen3-32B","messages":[{"role":"user","content":"run pytest"}]}`),
	})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/inference/background", bytes.NewReader(reqBody)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get(headerLLMWaitEstimate) == "" || rec.Header().Get(headerLLMQueueDepth) == "" {
		t.Fatalf("missing wait/queue headers: %v", rec.Header())
	}

	// Verify real Frame-1 notification arrives promptly with Stateful=true.
	select {
	case n := <-f1Ch:
		if n.ToolName != "Bash" || !n.Stateful || n.SessionID != "sess-stream-1" {
			t.Fatalf("unexpected Frame-1 notification: %+v", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Frame-1 notification")
	}

	// Verify completion callback arrives wrapped as PubSubPushEnvelope -> ResultMessage.
	select {
	case env := <-cbCh:
		rawWire, err := base64.StdEncoding.DecodeString(env.Message.Data)
		if err != nil {
			t.Fatalf("decode base64 envelope: %v", err)
		}
		var res ResultMessage
		if err := json.Unmarshal(rawWire, &res); err != nil {
			t.Fatalf("unmarshal ResultMessage: %v", err)
		}
		if res.ID != "req-stream-1" || res.StatusCode != 200 || !strings.Contains(res.Payload, "pytest -q") {
			t.Fatalf("unexpected completion ResultMessage: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for infer completion callback")
	}

	if !seenGated.Load() {
		t.Fatal("expected kv_transfer_params gating when kv_offload_enabled=false")
	}

	// Toggle KV offload on via /v1alpha/config, then invoke archive + prefetch.
	cfgRec := httptest.NewRecorder()
	srv.ServeHTTP(cfgRec, httptest.NewRequest(http.MethodPost, "/v1alpha/config", bytes.NewBufferString(`{"kv_offload_enabled":true}`)))
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("POST /v1alpha/config status = %d", cfgRec.Code)
	}

	archRec := httptest.NewRecorder()
	srv.ServeHTTP(archRec, httptest.NewRequest(http.MethodPost, "/v1alpha/sessions/sess-stream-1/archive", bytes.NewBufferString(`{"target_tier":"DRAM"}`)))
	if archRec.Code != http.StatusOK {
		t.Fatalf("archive status = %d", archRec.Code)
	}

	preRec := httptest.NewRecorder()
	srv.ServeHTTP(preRec, httptest.NewRequest(http.MethodPost, "/v1alpha/sessions/sess-stream-1/prefetch", bytes.NewBufferString(`{"sourceTier":"L2_DRAM"}`)))
	if preRec.Code != http.StatusOK {
		t.Fatalf("prefetch status = %d, body = %s", preRec.Code, preRec.Body.String())
	}
	if prewarmCalls.Load() != 1 {
		t.Fatalf("expected 1 real vLLM prefetch call, got %d", prewarmCalls.Load())
	}
}

func TestInferGatewayPubSubPublishAndPullRoundTrip(t *testing.T) {
	var (
		mu          sync.Mutex
		published   []PubSubRequest
		resultQueue []receivedPubSubMessage
		acked       []string
	)

	// Fake GCP Pub/Sub REST v1 server simulating llm-d-async producing a ResultMessage.
	psSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-wi-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, ":publish"):
			var body struct {
				Messages []struct {
					Data string `json:"data"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			for _, m := range body.Messages {
				raw, _ := base64.StdEncoding.DecodeString(m.Data)
				var req PubSubRequest
				_ = json.Unmarshal(raw, &req)
				mu.Lock()
				published = append(published, req)
				// Immediately enqueue a llm-d-async ResultMessage on results-sub.
				resWire, _ := json.Marshal(ResultMessage{
					ID:          req.ID,
					StatusCode:  200,
					ContentType: "application/json",
					Payload:     `{"id":"cmpl-ps-1","choices":[{"index":0,"message":{"role":"assistant","content":"hello from llm-d-async"},"finish_reason":"stop"}]}`,
				})
				resultQueue = append(resultQueue, receivedPubSubMessage{
					AckID: "ack-" + req.ID,
					Message: PubSubPushMessage{
						Data:        base64.StdEncoding.EncodeToString(resWire),
						MessageID:   "ps-msg-1",
						PublishTime: time.Now().UTC().Format(time.RFC3339Nano),
					},
				})
				mu.Unlock()
			}
			writeJSON(w, http.StatusOK, map[string]any{"messageIds": []string{"pub-1"}})

		case strings.HasSuffix(r.URL.Path, ":pull"):
			mu.Lock()
			out := resultQueue
			resultQueue = nil
			mu.Unlock()
			if len(out) == 0 {
				time.Sleep(25 * time.Millisecond)
			}
			writeJSON(w, http.StatusOK, map[string]any{"receivedMessages": out})

		case strings.HasSuffix(r.URL.Path, ":acknowledge"):
			var body struct {
				AckIDs []string `json:"ackIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			acked = append(acked, body.AckIDs...)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{})

		default:
			http.NotFound(w, r)
		}
	}))
	defer psSrv.Close()

	// Metadata server returning a Workload Identity token.
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing Metadata-Flavor", http.StatusForbidden)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "test-wi-token", "expires_in": 3600})
	}))
	defer metaSrv.Close()

	cbCh := make(chan PubSubPushEnvelope, 2)
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env PubSubPushEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cbCh <- env
		w.WriteHeader(http.StatusOK)
	}))
	defer cbSrv.Close()

	psClient, err := NewPubSubClient(PubSubConfig{
		ProjectID:        "example-gcp-project",
		ReqTopic:         "topo2-llm-requests",
		ResSub:           "topo2-llm-results-sub",
		APIBase:          psSrv.URL,
		MetadataTokenURL: metaSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewPubSubClient: %v", err)
	}

	srv, err := NewServer(Config{
		PubSub:           psClient,
		PubSubPullers:    1,
		KVOffloadEnabled: true,
		RequestTimeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	reqBody, _ := json.Marshal(AsyncInferRequest{
		RequestID:   "req-ps-1",
		SessionID:   "sess-ps-1",
		Model:       "Qwen/Qwen3-32B",
		CallbackURL: cbSrv.URL + "/v1/callbacks/infer",
		Metadata:    map[string]string{"dispatch_mode": "pubsub"},
		Payload:     json.RawMessage(`{"model":"Qwen/Qwen3-32B","messages":[{"role":"user","content":"ping"}]}`),
	})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/inference/background", bytes.NewReader(reqBody)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	select {
	case env := <-cbCh:
		rawWire, err := base64.StdEncoding.DecodeString(env.Message.Data)
		if err != nil {
			t.Fatalf("base64 decode: %v", err)
		}
		var res ResultMessage
		if err := json.Unmarshal(rawWire, &res); err != nil {
			t.Fatalf("unmarshal ResultMessage: %v", err)
		}
		if res.ID != "req-ps-1" || res.StatusCode != 200 || !strings.Contains(res.Payload, "hello from llm-d-async") {
			t.Fatalf("unexpected Pub/Sub ResultMessage: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Pub/Sub result callback")
	}

	// Wait briefly for ack call to complete.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(acked)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Verify synchronous POST /v1/chat/completions over Pub/Sub (X-Dispatch-Mode: pubsub).
	syncReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"Qwen/Qwen3-32B","messages":[{"role":"user","content":"sync ping"}]}`))
	syncReq.Header.Set("X-Dispatch-Mode", "pubsub")
	syncReq.Header.Set(headerSessionID, "sess-ps-sync")
	syncRec := httptest.NewRecorder()
	srv.ServeHTTP(syncRec, syncReq)
	if syncRec.Code != http.StatusOK || !strings.Contains(syncRec.Body.String(), "hello from llm-d-async") {
		t.Fatalf("unexpected sync pubsub response %d: %s", syncRec.Code, syncRec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(published) != 2 || published[0].ID != "req-ps-1" || published[0].Endpoint != "/v1/chat/completions" {
		t.Fatalf("unexpected published PubSubRequest: %+v", published)
	}
	if len(acked) < 1 || acked[0] != "ack-req-ps-1" {
		t.Fatalf("expected ack-req-ps-1, got %v", acked)
	}
}

func TestInferGatewaySyncChatCompletionsAndModels(t *testing.T) {
	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			fmt.Fprint(w, "data: {\"id\":\"cmpl-s\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
			flusher.Flush()
			fmt.Fprint(w, "data: [DONE]\n\n")
			flusher.Flush()
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":    "cmpl-sync-1",
			"model": "Qwen/Qwen3-32B",
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "direct sync ok"}, "finish_reason": "stop"},
			},
		})
	}))
	defer vllmSrv.Close()

	srv, err := NewServer(Config{
		DirectStreamURL: vllmSrv.URL,
		DefaultModel:    "Qwen/Qwen3-32B",
		RequestTimeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	// 1. GET /v1/models
	mRec := httptest.NewRecorder()
	srv.ServeHTTP(mRec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), "Qwen/Qwen3-32B") {
		t.Fatalf("unexpected /v1/models response %d: %s", mRec.Code, mRec.Body.String())
	}

	// 2. Non-streaming POST /v1/chat/completions
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"Qwen/Qwen3-32B","messages":[{"role":"user","content":"ping"}]}`))
	req.Header.Set(headerSessionID, "sess-sync-1")
	cRec := httptest.NewRecorder()
	srv.ServeHTTP(cRec, req)
	if cRec.Code != http.StatusOK || !strings.Contains(cRec.Body.String(), "direct sync ok") {
		t.Fatalf("unexpected sync chat response %d: %s", cRec.Code, cRec.Body.String())
	}
	if cRec.Header().Get(headerLLMWaitEstimate) == "" {
		t.Fatalf("missing %s header", headerLLMWaitEstimate)
	}

	// 3. Streaming POST /v1/chat/completions
	sReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"Qwen/Qwen3-32B","stream":true,"messages":[{"role":"user","content":"ping"}]}`))
	sRec := httptest.NewRecorder()
	srv.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusOK || !strings.Contains(sRec.Body.String(), "data: [DONE]") {
		t.Fatalf("unexpected streaming chat response %d: %s", sRec.Code, sRec.Body.String())
	}
}
