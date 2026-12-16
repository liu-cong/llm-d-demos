// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// A2A JSON-RPC 2.0 wire types compatible with kagent BYO A2A agents (v0.2 & v0.3).

type a2aRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type a2aPart struct {
	Kind string `json:"kind,omitempty"`
	Type string `json:"type,omitempty"`
	Text string `json:"text,omitempty"`
}

type a2aMessage struct {
	Kind      string    `json:"kind,omitempty"`
	MessageID string    `json:"messageId,omitempty"`
	Role      string    `json:"role"`
	Parts     []a2aPart `json:"parts"`
	ContextID string    `json:"contextId,omitempty"`
	TaskID    string    `json:"taskId,omitempty"`
}

type a2aSendParams struct {
	ID        string      `json:"id,omitempty"`
	SessionID string      `json:"sessionId,omitempty"`
	ContextID string      `json:"contextId,omitempty"`
	Message   *a2aMessage `json:"message,omitempty"`
}

type a2aTaskStatus struct {
	State     string      `json:"state"`
	Message   *a2aMessage `json:"message,omitempty"`
	Timestamp string      `json:"timestamp,omitempty"`
}

type a2aArtifact struct {
	ArtifactID string    `json:"artifactId"`
	Name       string    `json:"name,omitempty"`
	Parts      []a2aPart `json:"parts"`
}

type a2aTask struct {
	Kind      string        `json:"kind"`
	ID        string        `json:"id"`
	ContextID string        `json:"contextId"`
	Status    a2aTaskStatus `json:"status"`
	Artifacts []a2aArtifact `json:"artifacts,omitempty"`
	History   []a2aMessage  `json:"history,omitempty"`
}

func (s *Server) handleAgentCard(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name":            "topo2-coding-agent",
		"description":     "Topology 2 Split-Plane Autonomous Coding Agent backed by llm-d (infer-gateway + llm-d-async) and Agent Substrate gVisor actors (tool-executor).",
		"url":             s.publicURL,
		"version":         "1.0.0",
		"protocolVersion": "0.3.0",
		"capabilities": map[string]any{
			"streaming":              true,
			"pushNotifications":      false,
			"stateTransitionHistory": false,
		},
		"defaultInputModes":  []string{"text", "text/plain"},
		"defaultOutputModes": []string{"text", "text/plain"},
		"skills": []map[string]any{
			{
				"id":          "gvisor_sandbox_exec",
				"name":        "gVisor Sandbox Execution",
				"description": "Runs real shell commands and file operations inside an isolated per-session Agent Substrate gVisor actor via tool-executor.",
				"tags":        []string{"bash", "sandbox", "gvisor", "agent-substrate"},
				"examples":    []string{"Run `uname -a && hostname` in the sandbox and report the output."},
			},
			{
				"id":          "stateless_tool_search",
				"name":        "Sandbox Documentation Search",
				"description": "Runs WebSearch and TodoWrite tools via tool-executor against the Agent Substrate sandbox.",
				"tags":        []string{"search", "tool-executor", "agent-substrate"},
				"examples":    []string{"Search documentation for Agent Substrate gVisor snapshot restore."},
			},
		},
	})
}

func (s *Server) handleA2ARPC(w http.ResponseWriter, r *http.Request) {
	raw, err := readBoundedBody(r, s.maxBodyBytes)
	if err != nil {
		writeA2AError(w, nil, -32700, err.Error())
		return
	}
	var rpc a2aRPCRequest
	if err := json.Unmarshal(raw, &rpc); err != nil {
		writeA2AError(w, nil, -32700, fmt.Sprintf("invalid JSON-RPC payload: %v", err))
		return
	}
	if rpc.Method == "" {
		writeA2AError(w, rpc.ID, -32600, "method is required")
		return
	}

	switch rpc.Method {
	case "message/send", "tasks/send":
		s.handleA2ASend(w, r, rpc, false)
	case "message/stream", "tasks/sendSubscribe":
		s.handleA2ASend(w, r, rpc, true)
	case "tasks/get":
		s.handleA2ATaskGet(w, rpc)
	default:
		writeA2AError(w, rpc.ID, -32601, fmt.Sprintf("method %q not found", rpc.Method))
	}
}

func (s *Server) handleA2ASend(w http.ResponseWriter, r *http.Request, rpc a2aRPCRequest, streaming bool) {
	var params a2aSendParams
	if len(rpc.Params) > 0 {
		if err := json.Unmarshal(rpc.Params, &params); err != nil {
			writeA2AError(w, rpc.ID, -32602, fmt.Sprintf("invalid params: %v", err))
			return
		}
	}
	if params.Message == nil {
		writeA2AError(w, rpc.ID, -32602, "params.message is required")
		return
	}

	userText := extractA2APartsText(params.Message.Parts)
	if userText == "" {
		writeA2AError(w, rpc.ID, -32602, "params.message.parts must include non-empty text")
		return
	}

	taskID := firstNonEmpty(params.ID, params.Message.TaskID, "task-"+randomHex(8))
	contextID := firstNonEmpty(params.ContextID, params.Message.ContextID, params.SessionID, "ctx-"+randomHex(8))
	sessionID := firstNonEmpty(r.Header.Get(headerAgentSessionID), r.Header.Get(headerSessionID), contextID)

	s.requestsTotal.Add(1)

	if !streaming {
		res, err := s.runAgentLoop(r.Context(), modelGVisor, sessionID, []chatMessage{{Role: "user", Content: userText}}, nil, 1024, nil)
		if err != nil {
			s.errorsTotal.Add(1)
			log.Printf("A2A %s failed session=%s err=%v", rpc.Method, sessionID, err)
			writeA2AError(w, rpc.ID, -32000, err.Error())
			return
		}
		fullText := combineBadgesAndAnswer(res.Badges, res.FinalText)
		task := buildCompletedA2ATask(taskID, contextID, *params.Message, fullText)
		s.storeTask(task)
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result":  task,
		})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeA2AError(w, rpc.ID, -32000, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	sendEvent := func(result any) {
		envelope := map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result":  result,
		}
		b, err := json.Marshal(envelope)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	// Working event
	sendEvent(map[string]any{
		"kind":      "status-update",
		"taskId":    taskID,
		"contextId": contextID,
		"final":     false,
		"status": a2aTaskStatus{
			State:     "working",
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		},
	})

	artifactID := "art-" + randomHex(6)
	res, err := s.runAgentLoop(r.Context(), modelGVisor, sessionID, []chatMessage{{Role: "user", Content: userText}}, nil, 1024, func(badge string) {
		sendEvent(map[string]any{
			"kind":      "artifact-update",
			"taskId":    taskID,
			"contextId": contextID,
			"append":    true,
			"lastChunk": false,
			"artifact": a2aArtifact{
				ArtifactID: artifactID,
				Name:       "response",
				Parts:      []a2aPart{{Kind: "text", Type: "text", Text: badge}},
			},
		})
	})
	if err != nil {
		s.errorsTotal.Add(1)
		log.Printf("A2A stream %s failed session=%s err=%v", rpc.Method, sessionID, err)
		sendEvent(map[string]any{
			"kind":      "status-update",
			"taskId":    taskID,
			"contextId": contextID,
			"final":     true,
			"status": a2aTaskStatus{
				State:     "failed",
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Message: &a2aMessage{
					Kind:      "message",
					MessageID: "msg-" + randomHex(6),
					Role:      "agent",
					Parts:     []a2aPart{{Kind: "text", Type: "text", Text: err.Error()}},
				},
			},
		})
		return
	}

	fullText := combineBadgesAndAnswer(res.Badges, res.FinalText)
	task := buildCompletedA2ATask(taskID, contextID, *params.Message, fullText)
	s.storeTask(task)

	if res.FinalText != "" {
		sendEvent(map[string]any{
			"kind":      "artifact-update",
			"taskId":    taskID,
			"contextId": contextID,
			"append":    len(res.Badges) > 0,
			"lastChunk": true,
			"artifact": a2aArtifact{
				ArtifactID: artifactID,
				Name:       "response",
				Parts:      []a2aPart{{Kind: "text", Type: "text", Text: res.FinalText}},
			},
		})
	}

	sendEvent(map[string]any{
		"kind":      "status-update",
		"taskId":    taskID,
		"contextId": contextID,
		"final":     true,
		"status":    task.Status,
	})
}

func (s *Server) handleA2ATaskGet(w http.ResponseWriter, rpc a2aRPCRequest) {
	var params struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rpc.Params, &params); err != nil || strings.TrimSpace(params.ID) == "" {
		writeA2AError(w, rpc.ID, -32602, "params.id is required")
		return
	}
	s.taskMu.Lock()
	task, ok := s.tasks[params.ID]
	s.taskMu.Unlock()
	if !ok {
		writeA2AError(w, rpc.ID, -32001, fmt.Sprintf("task %q not found", params.ID))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      rpc.ID,
		"result":  task,
	})
}

func (s *Server) storeTask(task *a2aTask) {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	if _, exists := s.tasks[task.ID]; !exists {
		s.taskOrder = append(s.taskOrder, task.ID)
		for len(s.taskOrder) > maxStoredTasks {
			evict := s.taskOrder[0]
			s.taskOrder = s.taskOrder[1:]
			delete(s.tasks, evict)
		}
	}
	s.tasks[task.ID] = task
}

func buildCompletedA2ATask(taskID, contextID string, userMsg a2aMessage, answer string) *a2aTask {
	agentMsg := &a2aMessage{
		Kind:      "message",
		MessageID: "msg-" + randomHex(6),
		Role:      "agent",
		Parts:     []a2aPart{{Kind: "text", Type: "text", Text: answer}},
		ContextID: contextID,
		TaskID:    taskID,
	}
	return &a2aTask{
		Kind:      "task",
		ID:        taskID,
		ContextID: contextID,
		Status: a2aTaskStatus{
			State:     "completed",
			Message:   agentMsg,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		},
		Artifacts: []a2aArtifact{
			{
				ArtifactID: "art-" + randomHex(6),
				Name:       "response",
				Parts:      []a2aPart{{Kind: "text", Type: "text", Text: answer}},
			},
		},
		History: []a2aMessage{userMsg, *agentMsg},
	}
}

func extractA2APartsText(parts []a2aPart) string {
	var sb strings.Builder
	for _, p := range parts {
		t := strings.TrimSpace(p.Text)
		if t != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(t)
		}
	}
	return sb.String()
}

func combineBadgesAndAnswer(badges []string, answer string) string {
	var sb strings.Builder
	for _, b := range badges {
		sb.WriteString(b)
	}
	sb.WriteString(answer)
	return sb.String()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func writeA2AError(w http.ResponseWriter, id any, code int, msg string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
}
