/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
)

// Run stamps an applied EVAL_EFFORT on the summary and in the experiment name,
// stamps an effort another setting applied on the summary alone, and refuses
// an EVAL_EFFORT that is invalid or that the CLI does not apply before any
// case runs.
func TestRunEffort(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name           string
		level          effort.Level
		applied        effort.Level
		applies        bool
		wantErr        string
		wantEffort     effort.Level
		wantExperiment string
	}{
		{name: "no sweep", applies: false, wantExperiment: "effort-test"},
		{name: "applied", level: effort.XHigh, applies: true, wantEffort: effort.XHigh, wantExperiment: "effort-test-effort-xhigh"},
		{name: "set by another override", applied: effort.High, applies: true, wantEffort: effort.High, wantExperiment: "effort-test"},
		{name: "a sweep wins over another override", level: effort.XHigh, applied: effort.Low, applies: true, wantEffort: effort.XHigh, wantExperiment: "effort-test-effort-xhigh"},
		{name: "not applied", level: effort.Low, wantErr: `EVAL_EFFORT="low" is set, but this eval does not apply an effort to its agent`},
		{name: "invalid level", level: "extreme", applies: true, wantErr: `invalid effort level "extreme"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			ran := false
			err := Run(t.Context(), RunConfig[string, string]{
				ExperimentName: "effort-test",
				Backend:        "file",
				OutputDir:      dir,
				Cases:          []experiment.Case[string, string]{{Name: "a", Input: "a"}},
				Task: func(_ context.Context, in string) (string, error) {
					ran = true
					return in, nil
				},
				Info:          RunInfoFrom(BaseEnvConfig{Effort: tt.level}, &experiment.TraceStore[string]{}),
				AppliesEffort: tt.applies,
				AppliedEffort: tt.applied,
			})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Run: got = %v, want an error containing %q", err, tt.wantErr)
				}
				if ran {
					t.Error("Run ran a case before refusing the effort")
				}
				return
			}
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			paths, err := filepath.Glob(filepath.Join(dir, "eval-results-*.json"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("summaries: got = %v (err %v), want exactly one", paths, err)
			}
			summary, err := filesink.ReadSummary(paths[0])
			if err != nil {
				t.Fatalf("ReadSummary: %v", err)
			}
			if summary.Effort != tt.wantEffort {
				t.Errorf("summary effort: got = %q, want = %q", summary.Effort, tt.wantEffort)
			}
			if summary.Experiment != tt.wantExperiment {
				t.Errorf("summary experiment: got = %q, want = %q", summary.Experiment, tt.wantExperiment)
			}
		})
	}
}
