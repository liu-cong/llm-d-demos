// SPDX-License-Identifier: Apache-2.0

// Package tracelab implements the shared TraceLab v0.0.2 JSONL corpus loader,
// deterministic train/test splitter, analytical 32B-class LLM latency model,
// stateful/stateless tool classifier, and immutable empirical wait-time
// Estimator used across Agent Substrate cross-plane demos.
package tracelab

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
)

const (
	// Calibrated 32B-class analytical LLM latency constants (prefill + decode):
	// baseTTFT = 120ms, prefill = 1000/12000 ms/tok (12,000 tok/s),
	// prefix hit = 0.002ms/tok, autoregressive decode = 20ms/tok (50 tok/s).
	analyticalBaseTTFTMs       = 120.0
	analyticalPrefillMsPerTok  = 1000.0 / 12000.0
	analyticalPrefixMsPerTok   = 0.002
	analyticalDecodeMsPerToken = 20.0

	defaultLLMQueueStepMs   = 350.0
	defaultToolQueueStepMs  = 200.0
	defaultUnseenToolWaitMs = 350.0

	scannerInitialBufBytes = 64 * 1024
	scannerMaxLineBytes    = 16 * 1024 * 1024
)

// Route targets reported in X-Tool-Route-Target headers and execution results.
const (
	RouteTargetSubstrateActor   = "substrate-actor"
	RouteTargetStatelessPodPool = "stateless-pod-pool"
)

// Sentinel errors returned at package boundaries.
var (
	ErrEmptyPath      = errors.New("tracelab: dataset path must not be empty")
	ErrEmptySessions  = errors.New("tracelab: at least one session is required")
	ErrInvalidSession = errors.New("tracelab: invalid session record")
	ErrInvalidSplit   = errors.New("tracelab: trainRatio must be in (0, 1)")
)

// ToolCall represents a single tool invocation inside a TraceLab round.
type ToolCall struct {
	ToolName          string `json:"tool_name"`
	ToolWallLatencyMs int64  `json:"tool_wall_latency_ms"`
}

// Round represents one LLM turn and its resulting tool invocations in TraceLab.
type Round struct {
	RoundPK             int64      `json:"round_pk"`
	RoundIndex          int        `json:"round_index"`
	InputTokensTotal    int        `json:"input_tokens_total"`
	PrefixTokens        int        `json:"prefix_tokens"`
	NewlyAppendTokens   int        `json:"newly_append_tokens"`
	OutputTokens        int        `json:"output_tokens"`
	RoundToolWallSpanMs int64      `json:"round_tool_wall_span_ms"`
	ToolCalls           []ToolCall `json:"tool_calls"`
}

// Session represents one multi-round agent session from TraceLab replay JSONL.
type Session struct {
	SessionID           string  `json:"session_id"`
	Provider            string  `json:"provider"`
	Model               string  `json:"model"`
	NumRounds           int     `json:"num_rounds"`
	TotalToolCalls      int     `json:"total_tool_calls"`
	TotalToolWallSpanMs int64   `json:"total_tool_wall_span_ms"`
	TotalOutputTokens   int     `json:"total_output_tokens"`
	MaxInputTokensTotal int     `json:"max_input_tokens_total"`
	Rounds              []Round `json:"rounds"`
}

// QuantileStats holds empirical latency quantiles in milliseconds.
type QuantileStats struct {
	Count int     `json:"count"`
	P50Ms float64 `json:"p50_ms"`
	P75Ms float64 `json:"p75_ms"`
	P90Ms float64 `json:"p90_ms"`
}

// LLMEstimate describes an empirical LLM wait-time prediction.
type LLMEstimate struct {
	EstimatedMs float64 `json:"estimated_ms"`
	P50Ms       float64 `json:"p50_ms"`
	P90Ms       float64 `json:"p90_ms"`
	Source      string  `json:"source"`
}

// ToolEstimate describes an empirical tool wait-time prediction and routing class.
type ToolEstimate struct {
	ToolName    string  `json:"tool_name"`
	Stateful    bool    `json:"stateful"`
	RouteTarget string  `json:"route_target"`
	EstimatedMs float64 `json:"estimated_ms"`
	P50Ms       float64 `json:"p50_ms"`
	P75Ms       float64 `json:"p75_ms"`
	P90Ms       float64 `json:"p90_ms"`
	Source      string  `json:"source"`
}

// DefaultDatasetPath resolves the TraceLab dataset path strictly from
// DATASET_PATH or TRACELAB_PATH. It fails hard with ErrEmptyPath if neither
// environment variable is configured.
func DefaultDatasetPath() (string, error) {
	if p := strings.TrimSpace(os.Getenv("DATASET_PATH")); p != "" {
		return p, nil
	}
	if p := strings.TrimSpace(os.Getenv("TRACELAB_PATH")); p != "" {
		return p, nil
	}
	return "", ErrEmptyPath
}

// NormalizeToolName canonicalizes a tool name for lookup and classification.
func NormalizeToolName(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// IsStatefulTool reports whether toolName requires stateful workspace/shell
// execution inside a gVisor Agent Substrate actor rather than a stateless pod.
func IsStatefulTool(toolName string) bool {
	switch NormalizeToolName(toolName) {
	case "bash",
		"edit",
		"write",
		"read",
		"grep",
		"glob",
		"shell",
		"shell_command",
		"exec_command",
		"multiedit",
		"notebookedit",
		"apply_patch",
		"write_stdin",
		"exec",
		"run",
		"view_image":
		return true
	default:
		return false
	}
}

// IsKnownStatelessTool reports whether toolName is an explicitly recognized
// stateless tool routed to the stateless pod pool.
func IsKnownStatelessTool(toolName string) bool {
	switch NormalizeToolName(toolName) {
	case "websearch",
		"webfetch",
		"todowrite",
		"askuserquestion",
		"update_plan":
		return true
	default:
		return false
	}
}

// RouteTargetForTool returns the canonical route target header value.
func RouteTargetForTool(toolName string) string {
	if IsStatefulTool(toolName) {
		return RouteTargetSubstrateActor
	}
	return RouteTargetStatelessPodPool
}

// LoadSessions reads all TraceLab sessions from a JSONL or gzipped JSONL
// (.jsonl.gz) file at path.
func LoadSessions(path string) ([]Session, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, ErrEmptyPath
	}

	f, err := os.Open(trimmed)
	if err != nil {
		return nil, fmt.Errorf("tracelab: open %q: %w", trimmed, err)
	}
	defer f.Close()

	br := bufio.NewReader(f)
	hdr, _ := br.Peek(2)
	isGzip := strings.HasSuffix(strings.ToLower(trimmed), ".gz") ||
		(len(hdr) == 2 && hdr[0] == 0x1f && hdr[1] == 0x8b)

	var reader io.Reader = br
	if isGzip {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("tracelab: gzip open %q: %w", trimmed, err)
		}
		defer gz.Close()
		reader = gz
	}

	var sessions []Session
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, scannerInitialBufBytes), scannerMaxLineBytes)

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var s Session
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			return nil, fmt.Errorf("%w: line %d: %v", ErrInvalidSession, lineNum, err)
		}
		if strings.TrimSpace(s.SessionID) == "" {
			return nil, fmt.Errorf("%w: line %d: missing session_id", ErrInvalidSession, lineNum)
		}
		sessions = append(sessions, s)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("tracelab: scan %q: %w", trimmed, err)
	}
	if len(sessions) == 0 {
		return nil, fmt.Errorf("%w: %q contained 0 sessions", ErrEmptySessions, trimmed)
	}
	return sessions, nil
}

// SplitTrainTest partitions sessions into strictly disjoint train and test slices
// deterministically, stratified by provider so both halves preserve the provider mix.
func SplitTrainTest(sessions []Session, trainRatio float64) (train []Session, test []Session, err error) {
	if len(sessions) < 2 {
		return nil, nil, fmt.Errorf("%w: need at least 2 sessions to split, got %d", ErrEmptySessions, len(sessions))
	}
	if !(trainRatio > 0 && trainRatio < 1) {
		return nil, nil, fmt.Errorf("%w: got %v", ErrInvalidSplit, trainRatio)
	}

	// Group by provider and sort by SessionID for deterministic, zero-leakage splits.
	byProvider := make(map[string][]Session)
	for _, s := range sessions {
		byProvider[s.Provider] = append(byProvider[s.Provider], s)
	}
	providers := make([]string, 0, len(byProvider))
	for p := range byProvider {
		providers = append(providers, p)
	}
	sort.Strings(providers)

	for _, p := range providers {
		group := make([]Session, len(byProvider[p]))
		copy(group, byProvider[p])
		sort.Slice(group, func(i, j int) bool {
			return group[i].SessionID < group[j].SessionID
		})
		cut := int(math.Round(float64(len(group)) * trainRatio))
		if cut < 1 && len(group) > 1 {
			cut = 1
		}
		if cut >= len(group) && len(group) > 1 {
			cut = len(group) - 1
		}
		train = append(train, group[:cut]...)
		test = append(test, group[cut:]...)
	}
	return train, test, nil
}

// AnalyticalLLMLatencyMs computes baseline prefill + decode latency in
// milliseconds from token counts.
func AnalyticalLLMLatencyMs(inputTokens, prefixTokens, appendTokens, outputTokens int) float64 {
	if inputTokens < 0 {
		inputTokens = 0
	}
	if prefixTokens < 0 {
		prefixTokens = 0
	}
	if appendTokens < 0 {
		appendTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	if prefixTokens == 0 && inputTokens > appendTokens {
		prefixTokens = inputTokens - appendTokens
	}
	ms := analyticalBaseTTFTMs +
		float64(appendTokens)*analyticalPrefillMsPerTok +
		float64(prefixTokens)*analyticalPrefixMsPerTok +
		float64(outputTokens)*analyticalDecodeMsPerToken
	return Round2(ms)
}

// EstimateRoundLLMLatencyMs computes the calibrated LLM turn duration for a
// TraceLab round.
func EstimateRoundLLMLatencyMs(r Round) float64 {
	outTok := r.OutputTokens
	if len(r.ToolCalls) > 0 && outTok == 0 {
		outTok = 1
	}
	return AnalyticalLLMLatencyMs(r.InputTokensTotal, r.PrefixTokens, r.NewlyAppendTokens, outTok)
}

// Empirical TraceLab v0.0.2 per-tool latency priors (ms) used when no external
// TraceLab replay JSONL file is mounted. Immutable switch avoids mutable global maps.
func priorToolStats(normTool string) (QuantileStats, bool) {
	switch normTool {
	case "bash", "shell", "shell_command", "exec_command", "exec", "run":
		return QuantileStats{Count: 1, P50Ms: 2450, P75Ms: 4200, P90Ms: 9500}, true
	case "edit", "write", "multiedit", "apply_patch", "notebookedit":
		return QuantileStats{Count: 1, P50Ms: 650, P75Ms: 1100, P90Ms: 2100}, true
	case "read", "grep", "glob", "view_image":
		return QuantileStats{Count: 1, P50Ms: 320, P75Ms: 580, P90Ms: 1200}, true
	case "websearch":
		return QuantileStats{Count: 1, P50Ms: 1850, P75Ms: 2900, P90Ms: 4800}, true
	case "webfetch":
		return QuantileStats{Count: 1, P50Ms: 1400, P75Ms: 2200, P90Ms: 3600}, true
	case "todowrite", "update_plan":
		return QuantileStats{Count: 1, P50Ms: 120, P75Ms: 180, P90Ms: 300}, true
	case "askuserquestion":
		return QuantileStats{Count: 1, P50Ms: 3200, P75Ms: 5500, P90Ms: 12000}, true
	default:
		return QuantileStats{}, false
	}
}

// Estimator is an immutable, lock-free TraceLab latency estimator safe for
// concurrent HTTP handler access.
type Estimator struct {
	fittedSessions int
	fittedRounds   int
	fittedTools    int
	llmGlobal      QuantileStats
	llmByOutput    map[int]QuantileStats
	toolStats      map[string]QuantileStats
	toolGlobal     QuantileStats
}

// NewDefaultEstimator returns an Estimator backed by calibrated TraceLab v0.0.2
// empirical priors when no JSONL corpus path is configured.
func NewDefaultEstimator() *Estimator {
	return &Estimator{
		llmGlobal:   QuantileStats{Count: 0, P50Ms: 1850, P75Ms: 3200, P90Ms: 6400},
		llmByOutput: map[int]QuantileStats{},
		toolStats:   map[string]QuantileStats{},
		toolGlobal:  QuantileStats{Count: 0, P50Ms: 1650, P75Ms: 2800, P90Ms: 6200},
	}
}

// LoadEstimator parses a TraceLab JSONL or gzipped JSONL file and fits an Estimator.
func LoadEstimator(path string) (*Estimator, error) {
	sessions, err := LoadSessions(path)
	if err != nil {
		return nil, err
	}
	return FitEstimator(sessions)
}

// FitEstimator builds empirical quantile tables from TraceLab sessions.
func FitEstimator(sessions []Session) (*Estimator, error) {
	if len(sessions) == 0 {
		return nil, ErrEmptySessions
	}
	llmByOut := make(map[int][]float64)
	var llmAll []float64
	toolSamples := make(map[string][]float64)
	var toolAll []float64
	rounds := 0

	for _, s := range sessions {
		for _, r := range s.Rounds {
			rounds++
			lat := EstimateRoundLLMLatencyMs(r)
			llmAll = append(llmAll, lat)
			outTok := r.OutputTokens
			if len(r.ToolCalls) > 0 && outTok == 0 {
				outTok = 1
			}
			b := outputTokenBucket(outTok)
			llmByOut[b] = append(llmByOut[b], lat)

			for _, tc := range r.ToolCalls {
				norm := NormalizeToolName(tc.ToolName)
				if norm == "" || tc.ToolWallLatencyMs <= 0 {
					continue
				}
				v := float64(tc.ToolWallLatencyMs)
				toolSamples[norm] = append(toolSamples[norm], v)
				toolAll = append(toolAll, v)
			}
		}
	}

	outStats := make(map[int]QuantileStats, len(llmByOut))
	for b, vals := range llmByOut {
		outStats[b] = ComputeQuantiles(vals)
	}
	tStats := make(map[string]QuantileStats, len(toolSamples))
	for name, vals := range toolSamples {
		tStats[name] = ComputeQuantiles(vals)
	}

	est := &Estimator{
		fittedSessions: len(sessions),
		fittedRounds:   rounds,
		fittedTools:    len(toolAll),
		llmGlobal:      ComputeQuantiles(llmAll),
		llmByOutput:    outStats,
		toolStats:      tStats,
		toolGlobal:     ComputeQuantiles(toolAll),
	}
	if est.llmGlobal.Count == 0 {
		est.llmGlobal = QuantileStats{P50Ms: 1850, P75Ms: 3200, P90Ms: 6400}
	}
	if est.toolGlobal.Count == 0 {
		est.toolGlobal = QuantileStats{P50Ms: 1650, P75Ms: 2800, P90Ms: 6200}
	}
	return est, nil
}

// PredictLLM returns an empirical wait estimate in milliseconds for an async
// LLM request based on token hints and live queue depth.
func (e *Estimator) PredictLLM(inputTokens, prefixTokens, appendTokens, estOutputTokens, queueDepth int) LLMEstimate {
	if queueDepth < 0 {
		queueDepth = 0
	}
	queuePenalty := float64(queueDepth) * defaultLLMQueueStepMs

	if estOutputTokens > 0 || inputTokens > 0 || appendTokens > 0 {
		outTok := estOutputTokens
		if outTok <= 0 {
			outTok = 96
		}
		if appendTokens <= 0 && inputTokens > 0 {
			if prefixTokens > 0 && inputTokens > prefixTokens {
				appendTokens = inputTokens - prefixTokens
			} else {
				appendTokens = inputTokens
			}
		}
		base := AnalyticalLLMLatencyMs(inputTokens, prefixTokens, appendTokens, outTok)
		p50 := base
		p90 := Round2(base * 1.65)
		src := "analytical"
		if e != nil {
			if st, ok := e.llmByOutput[outputTokenBucket(outTok)]; ok && st.Count >= 3 {
				// Blend analytical token length with fitted TraceLab bucket median.
				p50 = Round2(0.5*base + 0.5*st.P50Ms)
				p90 = Round2(math.Max(p50, st.P90Ms))
				src = "tracelab+analytical"
			}
		}
		return LLMEstimate{
			EstimatedMs: Round2(p50 + queuePenalty),
			P50Ms:       p50,
			P90Ms:       p90,
			Source:      src,
		}
	}

	g := QuantileStats{P50Ms: 1850, P90Ms: 6400}
	src := "prior-global"
	if e != nil && e.llmGlobal.P50Ms > 0 {
		g = e.llmGlobal
		if e.fittedRounds > 0 {
			src = "tracelab-global"
		}
	}
	return LLMEstimate{
		EstimatedMs: Round2(g.P50Ms + queuePenalty),
		P50Ms:       g.P50Ms,
		P90Ms:       g.P90Ms,
		Source:      src,
	}
}

// PredictTool returns an empirical wait estimate and stateful/stateless routing
// classification for toolName given live tool queue depth.
func (e *Estimator) PredictTool(toolName string, queueDepth int) ToolEstimate {
	if queueDepth < 0 {
		queueDepth = 0
	}
	norm := NormalizeToolName(toolName)
	stateful := IsStatefulTool(norm)
	route := RouteTargetForTool(norm)
	queuePenalty := float64(queueDepth) * defaultToolQueueStepMs

	if e != nil {
		if st, ok := e.toolStats[norm]; ok && st.Count > 0 {
			// Use P75 for KV offload gating sensitivity.
			est := Round2(st.P75Ms + queuePenalty)
			return ToolEstimate{
				ToolName:    toolName,
				Stateful:    stateful,
				RouteTarget: route,
				EstimatedMs: est,
				P50Ms:       st.P50Ms,
				P75Ms:       st.P75Ms,
				P90Ms:       st.P90Ms,
				Source:      "tracelab-fitted",
			}
		}
	}
	if st, ok := priorToolStats(norm); ok {
		return ToolEstimate{
			ToolName:    toolName,
			Stateful:    stateful,
			RouteTarget: route,
			EstimatedMs: Round2(st.P75Ms + queuePenalty),
			P50Ms:       st.P50Ms,
			P75Ms:       st.P75Ms,
			P90Ms:       st.P90Ms,
			Source:      "tracelab-prior",
		}
	}

	base := defaultUnseenToolWaitMs
	if e != nil && e.toolGlobal.P50Ms > 0 {
		base = e.toolGlobal.P50Ms
	}
	return ToolEstimate{
		ToolName:    toolName,
		Stateful:    stateful,
		RouteTarget: route,
		EstimatedMs: Round2(base + queuePenalty),
		P50Ms:       base,
		P75Ms:       base,
		P90Ms:       Round2(base * 2.0),
		Source:      "global-default",
	}
}

// Stats returns summary counts of the loaded TraceLab corpus.
func (e *Estimator) Stats() (sessions, rounds, tools int) {
	if e == nil {
		return 0, 0, 0
	}
	return e.fittedSessions, e.fittedRounds, e.fittedTools
}

// ComputeQuantiles computes Count, P50Ms, P75Ms, and P90Ms using linear
// interpolation without mutating the caller's slice.
func ComputeQuantiles(vals []float64) QuantileStats {
	if len(vals) == 0 {
		return QuantileStats{}
	}
	sorted := make([]float64, len(vals))
	copy(sorted, vals)
	sort.Float64s(sorted)
	return QuantileStats{
		Count: len(sorted),
		P50Ms: Round2(PercentileSorted(sorted, 0.50)),
		P75Ms: Round2(PercentileSorted(sorted, 0.75)),
		P90Ms: Round2(PercentileSorted(sorted, 0.90)),
	}
}

// PercentileSorted returns the linear-interpolated quantile p in [0, 1] of an
// already-sorted non-decreasing slice.
func PercentileSorted(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[len(sorted)-1]
	}
	idx := p * float64(len(sorted)-1)
	lo := int(math.Floor(idx))
	hi := int(math.Ceil(idx))
	if lo == hi {
		return sorted[lo]
	}
	weight := idx - float64(lo)
	return sorted[lo]*(1-weight) + sorted[hi]*weight
}

// Round2 rounds v to two decimal places.
func Round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func outputTokenBucket(tokens int) int {
	switch {
	case tokens <= 32:
		return 0
	case tokens <= 128:
		return 1
	case tokens <= 512:
		return 2
	default:
		return 3
	}
}
