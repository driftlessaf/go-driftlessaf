/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment_test

import (
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"github.com/google/go-cmp/cmp"
)

func TestUsageFromTraces(t *testing.T) {
	t.Parallel()

	start := time.Unix(100, 0)

	tests := []struct {
		name   string
		traces []*agenttrace.Trace[string]
		want   experiment.Usage
	}{{
		name: "no traces",
		want: experiment.Usage{},
	}, {
		name: "attempts are summed",
		traces: []*agenttrace.Trace[string]{{
			Turns: []agenttrace.RecordedTurn{
				{Protocol: "google-gen-ai", InputTokens: 1000, OutputTokens: 200, CacheReadTokens: 600},
				{Protocol: "google-gen-ai", InputTokens: 500, OutputTokens: 100},
			},
			ToolCalls: []*agenttrace.ToolCall[string]{{}, {}},
			StartTime: start,
			EndTime:   start.Add(250 * time.Millisecond),
		}, {
			Turns:     []agenttrace.RecordedTurn{{Protocol: "google-gen-ai", InputTokens: 300, OutputTokens: 30}},
			ToolCalls: []*agenttrace.ToolCall[string]{{}},
			StartTime: start,
			EndTime:   start.Add(time.Second),
		}},
		want: experiment.Usage{
			Attempts: 2, InputTokens: 1800, OutputTokens: 330, CacheReadTokens: 600,
			PromptTokens: 1800, ToolCalls: 3, LatencyMS: 1250,
		},
	}, {
		// Anthropic reports cache reads and creation outside its input count.
		name: "anthropic messages cached input",
		traces: []*agenttrace.Trace[string]{{
			Turns: []agenttrace.RecordedTurn{{
				Protocol: "anthropic-messages", InputTokens: 100, OutputTokens: 20,
				CacheReadTokens: 800, CacheCreationTokens: 50,
			}},
		}},
		want: experiment.Usage{
			Attempts: 1, InputTokens: 100, OutputTokens: 20, CacheReadTokens: 800,
			CacheCreationTokens: 50, PromptTokens: 950,
		},
	}, {
		name: "claude turn without a recorded protocol",
		traces: []*agenttrace.Trace[string]{{
			Turns: []agenttrace.RecordedTurn{{
				Model: "claude-sonnet-4-6@default", InputTokens: 100, CacheReadTokens: 800,
			}},
		}},
		want: experiment.Usage{Attempts: 1, InputTokens: 100, CacheReadTokens: 800, PromptTokens: 900},
	}, {
		// time.Since(StartTime) would inflate the latency of a trace that
		// never recorded an end time.
		name: "incomplete trace has no latency",
		traces: []*agenttrace.Trace[string]{{
			Turns:     []agenttrace.RecordedTurn{{Protocol: "google-gen-ai", InputTokens: 100, OutputTokens: 20}},
			StartTime: start,
		}},
		want: experiment.Usage{Attempts: 1, InputTokens: 100, OutputTokens: 20, PromptTokens: 100},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if diff := cmp.Diff(tt.want, experiment.UsageFromTraces(tt.traces)); diff != "" {
				t.Errorf("UsageFromTraces (-want +got):\n%s", diff)
			}
		})
	}
}
