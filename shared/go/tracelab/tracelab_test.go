// SPDX-License-Identifier: Apache-2.0

package tracelab

import (
	"compress/gzip"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestDefaultDatasetPath(t *testing.T) {
	t.Setenv("DATASET_PATH", "")
	t.Setenv("TRACELAB_PATH", "")
	if _, err := DefaultDatasetPath(); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("expected ErrEmptyPath when unset, got %v", err)
	}

	t.Setenv("DATASET_PATH", "   ")
	t.Setenv("TRACELAB_PATH", "\t")
	if _, err := DefaultDatasetPath(); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("expected ErrEmptyPath for whitespace, got %v", err)
	}

	t.Setenv("TRACELAB_PATH", "/tmp/from-tracelab.jsonl")
	got, err := DefaultDatasetPath()
	if err != nil || got != "/tmp/from-tracelab.jsonl" {
		t.Fatalf("DefaultDatasetPath() = (%q, %v), want (/tmp/from-tracelab.jsonl, nil)", got, err)
	}

	t.Setenv("DATASET_PATH", "/tmp/from-dataset.jsonl")
	got, err = DefaultDatasetPath()
	if err != nil || got != "/tmp/from-dataset.jsonl" {
		t.Fatalf("DATASET_PATH should take precedence: got (%q, %v)", got, err)
	}
}

func TestToolClassification(t *testing.T) {
	stateful := []string{"Bash", "Edit", "Write", "Read", "Grep", "Glob", "shell", "exec_command", "apply_patch", "view_image"}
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

	if IsStatefulTool("custom_api") || IsKnownStatelessTool("custom_api") {
		t.Errorf("unknown tool should not match stateful or known stateless tables")
	}
	if got := RouteTargetForTool("custom_api"); got != RouteTargetStatelessPodPool {
		t.Errorf("unknown tool route = %q, want %q", got, RouteTargetStatelessPodPool)
	}
}

func TestLoadSessionsPlainAndGzip(t *testing.T) {
	dir := t.TempDir()
	sample := `{"session_id":"s1","provider":"claude","model":"qwen3-32b","rounds":[{"round_index":0,"input_tokens_total":4000,"prefix_tokens":2000,"newly_append_tokens":2000,"output_tokens":120,"tool_calls":[{"tool_name":"Bash","tool_wall_latency_ms":3200},{"tool_name":"WebSearch","tool_wall_latency_ms":1900}]},{"round_index":1,"input_tokens_total":6000,"prefix_tokens":4500,"newly_append_tokens":1500,"output_tokens":90,"tool_calls":[{"tool_name":"Bash","tool_wall_latency_ms":4800},{"tool_name":"TodoWrite","tool_wall_latency_ms":110}]}]}` + "\n\n"

	plainPath := filepath.Join(dir, "sessions.jsonl")
	if err := os.WriteFile(plainPath, []byte(sample), 0o600); err != nil {
		t.Fatalf("write plain: %v", err)
	}
	plainSessions, err := LoadSessions(plainPath)
	if err != nil {
		t.Fatalf("LoadSessions(plain) failed: %v", err)
	}
	if len(plainSessions) != 1 || plainSessions[0].SessionID != "s1" {
		t.Fatalf("unexpected plain sessions: %+v", plainSessions)
	}

	for _, name := range []string{"sessions.jsonl.gz", "sessions-magic-only.bin"} {
		gzPath := filepath.Join(dir, name)
		f, err := os.Create(gzPath)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		zw := gzip.NewWriter(f)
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
			t.Fatalf("LoadEstimator(%s) failed: %v", name, err)
		}
		s, r, tc := est.Stats()
		if s != 1 || r != 2 || tc != 4 {
			t.Fatalf("Stats() = (%d, %d, %d), want (1, 2, 4)", s, r, tc)
		}
	}
}

func TestLoadSessionsErrors(t *testing.T) {
	if _, err := LoadSessions("   "); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("expected ErrEmptyPath, got %v", err)
	}
	if _, err := FitEstimator(nil); !errors.Is(err, ErrEmptySessions) {
		t.Fatalf("expected ErrEmptySessions, got %v", err)
	}

	dir := t.TempDir()
	badJSON := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(badJSON, []byte("{not-json\n"), 0o600); err != nil {
		t.Fatalf("write bad jsonl: %v", err)
	}
	if _, err := LoadSessions(badJSON); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("expected ErrInvalidSession, got %v", err)
	}

	missingID := filepath.Join(dir, "missing_id.jsonl")
	if err := os.WriteFile(missingID, []byte(`{"provider":"claude","rounds":[]}`+"\n"), 0o600); err != nil {
		t.Fatalf("write missing id: %v", err)
	}
	if _, err := LoadSessions(missingID); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("expected ErrInvalidSession for missing session_id, got %v", err)
	}

	emptyFile := filepath.Join(dir, "empty.jsonl")
	if err := os.WriteFile(emptyFile, []byte("   \n"), 0o600); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	if _, err := LoadSessions(emptyFile); !errors.Is(err, ErrEmptySessions) {
		t.Fatalf("expected ErrEmptySessions for empty file, got %v", err)
	}
}

func TestSplitTrainTest(t *testing.T) {
	sessions := []Session{
		{SessionID: "c2", Provider: "claude"},
		{SessionID: "c1", Provider: "claude"},
		{SessionID: "c3", Provider: "claude"},
		{SessionID: "c4", Provider: "claude"},
		{SessionID: "x2", Provider: "codex"},
		{SessionID: "x1", Provider: "codex"},
	}

	train, test, err := SplitTrainTest(sessions, 0.5)
	if err != nil {
		t.Fatalf("SplitTrainTest failed: %v", err)
	}
	if len(train) != 3 || len(test) != 3 {
		t.Fatalf("expected 3/3 split, got %d/%d", len(train), len(test))
	}

	seen := make(map[string]bool)
	for _, s := range train {
		seen[s.SessionID] = true
	}
	for _, s := range test {
		if seen[s.SessionID] {
			t.Fatalf("data leakage: %s in both train and test", s.SessionID)
		}
	}

	if _, _, err := SplitTrainTest(sessions[:1], 0.5); !errors.Is(err, ErrEmptySessions) {
		t.Fatalf("expected ErrEmptySessions for <2 sessions, got %v", err)
	}
	for _, bad := range []float64{0, 1, -0.1, 1.2, math.NaN()} {
		if _, _, err := SplitTrainTest(sessions, bad); !errors.Is(err, ErrInvalidSplit) {
			t.Fatalf("expected ErrInvalidSplit for ratio=%v, got %v", bad, err)
		}
	}
}

func TestEstimatorPredictAndConcurrency(t *testing.T) {
	sessions := []Session{
		{
			SessionID: "s1",
			Provider:  "claude",
			Rounds: []Round{
				{
					RoundIndex:        0,
					InputTokensTotal:  4000,
					PrefixTokens:      2000,
					NewlyAppendTokens: 2000,
					OutputTokens:      0,
					ToolCalls: []ToolCall{
						{ToolName: "Bash", ToolWallLatencyMs: 3200},
						{ToolName: "WebSearch", ToolWallLatencyMs: 1900},
					},
				},
				{
					RoundIndex:        1,
					InputTokensTotal:  6000,
					PrefixTokens:      4500,
					NewlyAppendTokens: 1500,
					OutputTokens:      120,
					ToolCalls: []ToolCall{
						{ToolName: "Bash", ToolWallLatencyMs: 4800},
						{ToolName: "TodoWrite", ToolWallLatencyMs: 110},
					},
				},
				{
					RoundIndex:        2,
					InputTokensTotal:  8000,
					PrefixTokens:      7000,
					NewlyAppendTokens: 1000,
					OutputTokens:      80,
					ToolCalls:         nil,
				},
				{
					RoundIndex:        3,
					InputTokensTotal:  9000,
					PrefixTokens:      8000,
					NewlyAppendTokens: 1000,
					OutputTokens:      100,
					ToolCalls:         nil,
				},
			},
		},
	}

	if got := EstimateRoundLLMLatencyMs(sessions[0].Rounds[0]); got != AnalyticalLLMLatencyMs(4000, 2000, 2000, 1) {
		t.Fatalf("tool round with 0 output tokens = %.2f, want 1-token clamp", got)
	}
	if got := AnalyticalLLMLatencyMs(-10, -5, -1, -2); got != 120.0 {
		t.Fatalf("negative inputs should clamp to base TTFT 120.0, got %.2f", got)
	}

	est, err := FitEstimator(sessions)
	if err != nil {
		t.Fatalf("FitEstimator: %v", err)
	}

	bashEst := est.PredictTool("Bash", 0)
	if !bashEst.Stateful || bashEst.RouteTarget != RouteTargetSubstrateActor || bashEst.Source != "tracelab-fitted" {
		t.Fatalf("unexpected Bash estimate: %+v", bashEst)
	}
	bashQueued := est.PredictTool("Bash", 3)
	if bashQueued.EstimatedMs <= bashEst.EstimatedMs {
		t.Fatalf("expected queue depth to increase estimate: q0=%v q3=%v", bashEst.EstimatedMs, bashQueued.EstimatedMs)
	}

	unseenPrior := est.PredictTool("WebFetch", 0)
	if unseenPrior.Source != "tracelab-prior" {
		t.Fatalf("expected tracelab-prior for WebFetch, got %+v", unseenPrior)
	}
	unseenGlobal := est.PredictTool("custom_tool", 0)
	if unseenGlobal.Source != "global-default" {
		t.Fatalf("expected global-default for custom_tool, got %+v", unseenGlobal)
	}

	llmEst := est.PredictLLM(8000, 6000, 2000, 100, 2)
	if llmEst.Source != "tracelab+analytical" || llmEst.EstimatedMs <= 500 {
		t.Fatalf("unexpected LLM estimate: %+v", llmEst)
	}
	llmNoHints := est.PredictLLM(0, 0, 0, 0, 0)
	if llmNoHints.Source != "tracelab-global" {
		t.Fatalf("expected tracelab-global when no token hints given, got %+v", llmNoHints)
	}

	defEst := NewDefaultEstimator()
	if s, r, tc := defEst.Stats(); s != 0 || r != 0 || tc != 0 {
		t.Fatalf("default estimator stats = (%d,%d,%d), want (0,0,0)", s, r, tc)
	}
	var nilEst *Estimator
	if s, r, tc := nilEst.Stats(); s != 0 || r != 0 || tc != 0 {
		t.Fatalf("nil estimator stats = (%d,%d,%d), want (0,0,0)", s, r, tc)
	}
	if got := nilEst.PredictLLM(0, 0, 0, 0, 0); got.Source != "prior-global" {
		t.Fatalf("nil PredictLLM source = %q, want prior-global", got.Source)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				_ = est.PredictLLM(8000, 6000, 2000, 100, id%4)
				_ = est.PredictTool("Bash", id%3)
				_, _, _ = est.Stats()
			}
		}(g)
	}
	wg.Wait()
}
