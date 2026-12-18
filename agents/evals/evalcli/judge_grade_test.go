/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/gate"
	"chainguard.dev/driftlessaf/agents/judge"
)

// Only the external judge is replaced. The real golden callback, retries,
// per-case adapter, file runner, and gate process the missing grade.
type unavailableJudge struct{ calls int }

var _ judge.Interface = (*unavailableJudge)(nil)

func (j *unavailableJudge) Judge(context.Context, *judge.Request) (*judge.Judgement, error) {
	j.calls++
	return nil, errors.New("synthetic judge outage")
}

func TestJudgeOutageIsUnmeasuredAndBlocksIncompleteCohort(t *testing.T) {
	t.Parallel()
	store := &experiment.TraceStore[string]{}
	unavailable := &unavailableJudge{}
	dir := t.TempDir()
	if err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "judge-coverage",
		Backend:        "file",
		OutputDir:      dir,
		Cases: []experiment.Case[string, string]{
			{Name: "measured", Input: "measured"},
			{Name: "unmeasured", Input: "unmeasured"},
			{Name: "missing-trace", Input: "missing-trace"},
		},
		Task: func(_ context.Context, input string) (string, error) {
			if input == "missing-trace" {
				return "", errors.New("synthetic task failure before trace capture")
			}
			store.Store(input, &agenttrace.Trace[string]{Result: "review"})
			return "review", nil
		},
		Scorers: PerCaseJudgeScorers([]string{"judge-quality", "no-errors"}, store,
			func(input string) map[string]evals.ObservableTraceCallback[string] {
				quality := judge.NewGoldenEval[string](unavailable, "quality", "reference")
				if input == "measured" {
					quality = func(o evals.Observer, _ *agenttrace.Trace[string]) { o.Grade(1, "measured pass") }
				}
				return map[string]evals.ObservableTraceCallback[string]{
					"judge-quality": quality,
					"no-errors":     evals.NoErrors[string](),
				}
			}),
	}); err != nil {
		t.Fatal(err)
	}
	if unavailable.calls != judge.DefaultRetryConfig().MaxRetries+1 {
		t.Errorf("judge calls = %d, want all configured attempts", unavailable.calls)
	}
	paths, err := filepath.Glob(filepath.Join(dir, "eval-results-*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("summary paths = %v, error = %v; want one summary", paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	summary, err := gate.ParseSummary(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(summary.Cases); got != 3 {
		t.Fatalf("summary cases = %d, want 3", got)
	}
	for _, c := range summary.Cases {
		_, measured := c.Scores["judge-quality"]
		if measured != (c.Name == "measured") {
			t.Errorf("case %q measured = %v, want %v", c.Name, measured, c.Name == "measured")
		}
		wantStructural := 1.0
		if c.Name == "missing-trace" {
			wantStructural = 0
		}
		if got, ok := c.Scores["no-errors"]; !ok || got != wantStructural {
			t.Errorf("case %q structural score = %v (present %v), want %v", c.Name, got, ok, wantStructural)
		}
	}
	if got := summary.Means["judge-quality"]; got != 1 {
		t.Errorf("measured mean = %v, want 1 (outage is neither a zero nor a pass)", got)
	}
	if assessment := gate.Evaluate("cohort", gate.AgentThresholds{
		MinCases: 3,
		Scorers: map[string]gate.ScorerThreshold{
			"judge-quality": {MinPass: 0},
		},
	}, summary); !assessment.Blocked {
		t.Error("gate blocked = false, want true for incomplete judge coverage even with min_pass=0")
	}
}
