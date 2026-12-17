// SPDX-License-Identifier: Apache-2.0

package tracelab

import (
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestToolClassification(t *testing.T) {
	stateful := []string{"Bash", "Edit", "Write", "Read", "Grep", "Glob", "shell", "exec_command"}
	for _, name := range stateful {
		if !IsStatefulTool(name) {
			t.Errorf("expected %q to be stateful", name)
		}
		if got := RouteTargetForTool(name); got != RouteTargetSubstrateActor {
			t.Errorf("RouteTargetForTool(%q) = %q, want %q", name, got, RouteTargetSubstrateActor)
		}
	}

	stateless := []string{"WebSearch", "WebFetch", "TodoWrite", "AskUserQuestion", "update_plan"}
	for _, name := range stateless {
		if IsStatefulTool(name) {
			t.Errorf("expected %q to be stateless", name)
		}
		if !IsKnownStatelessTool(name) {
			t.Errorf("expected %q to be a known stateless tool", name)
		}
		if got := RouteTargetForTool(name); got != RouteTargetStatelessPodPool {
			t.Errorf("RouteTargetForTool(%q) = %q, want %q", name, got, RouteTargetStatelessPodPool)
		}
	}
}

func TestLoadEstimatorGzipAndPredict(t *testing.T) {
	dir := t.TempDir()
	gzPath := filepath.Join(dir, "sessions.jsonl.gz")
	f, err := os.Create(gzPath)
	if err != nil {
		t.Fatalf("create gz: %v", err)
	}
	zw := gzip.NewWriter(f)
	sample := `{"session_id":"s1","provider":"anthropic","model":"qwen3-32b","rounds":[{"round_index":0,"input_tokens_total":4000,"prefix_tokens":2000,"newly_append_tokens":2000,"output_tokens":120,"tool_calls":[{"tool_name":"Bash","tool_wall_latency_ms":3200},{"tool_name":"WebSearch","tool_wall_latency_ms":1900}]},{"round_index":1,"input_tokens_total":6000,"prefix_tokens":4500,"newly_append_tokens":1500,"output_tokens":90,"tool_calls":[{"tool_name":"Bash","tool_wall_latency_ms":4800},{"tool_name":"TodoWrite","tool_wall_latency_ms":110}]}]}` + "\n"
	if _, err := zw.Write([]byte(sample)); err != nil {
		t.Fatalf("write gz: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close gz: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close file: %v", err)
	}

	est, err := LoadEstimator(gzPath)
	if err != nil {
		t.Fatalf("LoadEstimator failed: %v", err)
	}
	s, r, tc := est.Stats()
	if s != 1 || r != 2 || tc != 4 {
		t.Fatalf("Stats() = (%d, %d, %d), want (1, 2, 4)", s, r, tc)
	}

	bashEst := est.PredictTool("Bash", 0)
	if !bashEst.Stateful || bashEst.RouteTarget != RouteTargetSubstrateActor {
		t.Fatalf("unexpected Bash classification: %+v", bashEst)
	}
	if bashEst.Source != "tracelab-fitted" || bashEst.EstimatedMs < 3200 {
		t.Fatalf("unexpected Bash estimate: %+v", bashEst)
	}

	bashQueued := est.PredictTool("Bash", 3)
	if bashQueued.EstimatedMs <= bashEst.EstimatedMs {
		t.Fatalf("expected queue depth to increase estimate: q0=%v q3=%v", bashEst.EstimatedMs, bashQueued.EstimatedMs)
	}

	todoEst := est.PredictTool("TodoWrite", 0)
	if todoEst.Stateful || todoEst.RouteTarget != RouteTargetStatelessPodPool {
		t.Fatalf("unexpected TodoWrite classification: %+v", todoEst)
	}

	llmEst := est.PredictLLM(8000, 6000, 2000, 120, 2)
	if llmEst.EstimatedMs <= 500 {
		t.Fatalf("expected LLM estimate > 500ms, got %+v", llmEst)
	}
}

func TestLoadSessionsErrors(t *testing.T) {
	if _, err := LoadSessions("   "); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("expected ErrEmptyPath, got %v", err)
	}
	if _, err := FitEstimator(nil); !errors.Is(err, ErrEmptySessions) {
		t.Fatalf("expected ErrEmptySessions, got %v", err)
	}
	badPath := filepath.Join(t.TempDir(), "bad.jsonl")
	if err := os.WriteFile(badPath, []byte("{not-json\n"), 0o600); err != nil {
		t.Fatalf("write bad jsonl: %v", err)
	}
	if _, err := LoadSessions(badPath); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("expected ErrInvalidSession, got %v", err)
	}
}
