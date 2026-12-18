/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment_test

import (
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

func TestPrepareCaseContextDefaultAgentName(t *testing.T) {
	tests := []struct {
		name   string
		preset string
		want   string
	}{{
		name: "defaults to experiment",
		want: "my-experiment",
	}, {
		name:   "preserves preset name",
		preset: "preset",
		want:   "preset",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			if tt.preset != "" {
				ctx = agenttrace.WithDefaultAgentName(ctx, tt.preset)
			}
			var store experiment.TraceStore[string]
			got := experiment.PrepareCaseContext(ctx, "my-experiment", "case", &store, new(int))
			if name := agenttrace.GetDefaultAgentName(got); name != tt.want {
				t.Errorf("GetDefaultAgentName() = %q, want %q", name, tt.want)
			}
		})
	}
}
