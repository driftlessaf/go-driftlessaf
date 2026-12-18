/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment

import (
	"strings"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/modelrouter"
)

// Usage is the model usage of one case's Task, summed over every trace the
// Task recorded. A Task that retries its agent records one trace per attempt,
// and every attempt is billed.
type Usage struct {
	// Attempts is the number of traces the Task recorded.
	Attempts int `json:"attempts"`
	// InputTokens, OutputTokens, CacheReadTokens and CacheCreationTokens are
	// the provider-reported counts, summed over turns.
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens"`
	// PromptTokens is every prompt token the model processed, whether or not
	// it was served from cache. Anthropic's Messages API reports cache reads
	// and cache creation separately from its input count, so they are added
	// to it. The other APIs include cache reads in their input count.
	PromptTokens int64 `json:"prompt_tokens"`
	ToolCalls    int64 `json:"tool_calls"`
	// LatencyMS is the summed wall-clock duration of the traces that
	// recorded both a start and an end time.
	LatencyMS int64 `json:"latency_ms"`
}

// UsageFromTraces sums the usage of every trace one case's Task recorded.
func UsageFromTraces[O any](traces []*agenttrace.Trace[O]) Usage {
	u := Usage{Attempts: len(traces)}
	for _, trace := range traces {
		for _, turn := range trace.Turns {
			u.InputTokens += turn.InputTokens
			u.OutputTokens += turn.OutputTokens
			u.CacheReadTokens += turn.CacheReadTokens
			u.CacheCreationTokens += turn.CacheCreationTokens
			u.PromptTokens += promptTokens(turn)
		}
		u.ToolCalls += int64(len(trace.ToolCalls))

		// trace.Duration() falls back to time.Since(StartTime) on a zero
		// EndTime, which would add an inflated value for an incomplete trace.
		if !trace.StartTime.IsZero() && !trace.EndTime.IsZero() {
			u.LatencyMS += trace.EndTime.Sub(trace.StartTime).Milliseconds()
		}
	}

	return u
}

func promptTokens(turn agenttrace.RecordedTurn) int64 {
	if !reportsCacheSeparately(turn) {
		return turn.InputTokens
	}

	return turn.InputTokens + turn.CacheReadTokens + turn.CacheCreationTokens
}

// reportsCacheSeparately reports whether the turn's API counts cached input
// outside its input count. Turns recorded before the protocol was attributed
// fall back to the model name.
func reportsCacheSeparately(turn agenttrace.RecordedTurn) bool {
	if turn.Protocol != "" {
		return modelrouter.Protocol(turn.Protocol) == modelrouter.ProtocolAnthropicMessages
	}

	model := strings.ToLower(turn.Model)
	model = strings.TrimPrefix(model, "anthropic/")

	return strings.HasPrefix(model, "claude-")
}
