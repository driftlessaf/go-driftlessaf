/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals/evalcli"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
)

func testConfig(t *testing.T) *config {
	t.Helper()
	return &config{
		ExperimentName: "unit-converter-eval",
		AgentName:      "unit-converter",
		TestdataDir:    "testdata",
		OutputDir:      t.TempDir(),
	}
}

var gated = evalcli.Flags{Gate: true, Thresholds: "thresholds.yaml"}

// The agent passes every case, so the run meets its threshold contract and
// the file sink records a perfect mean for each scorer.
func TestSuitePassesItsGate(t *testing.T) {
	cfg := testConfig(t)
	if err := run(t.Context(), cfg, gated, convert); err != nil {
		t.Fatalf("run: %v", err)
	}

	paths, err := filepath.Glob(filepath.Join(cfg.OutputDir, "eval-results-*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("summaries: got = %v (err %v), want exactly one", paths, err)
	}
	s, err := filesink.ReadSummary(paths[0])
	if err != nil {
		t.Fatalf("ReadSummary: %v", err)
	}
	if len(s.Cases) != 4 {
		t.Errorf("cases: got = %d, want = 4", len(s.Cases))
	}
	want := map[string]float64{"no-errors": 1, "calls-lookup": 1, "correct-answer": 1}
	got := map[string]float64{"no-errors": s.Means["no-errors"], "calls-lookup": s.Means["calls-lookup"], "correct-answer": s.Means["correct-answer"]}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("score means (-want, +got):\n%s", diff)
	}
}

// Each broken agent fails a different scorer, and the gate stops the run.
func TestGateBlocksBrokenAgents(t *testing.T) {
	for _, tc := range []struct {
		name       string
		agent      agentFunc
		wantScorer string
	}{{
		name: "wrong answer",
		agent: func(ctx context.Context, q *Question) (*Answer, error) {
			a, err := convert(ctx, q)
			if err != nil {
				return nil, err
			}
			a.Value++
			return a, nil
		},
		wantScorer: "correct-answer",
	}, {
		name: "answer without the tool",
		agent: func(ctx context.Context, q *Question) (*Answer, error) {
			// A right answer from a guess still fails: the suite also
			// checks how the agent got there.
			_, done := agenttrace.StartTrace[*Answer](ctx, "guess")
			c := conversions[[2]string{q.From, q.To}]
			a := &Answer{Value: q.Value*c.scale + c.offset, Unit: q.To}
			done(a, nil)
			return a, nil
		},
		wantScorer: "calls-lookup",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			err := run(t.Context(), testConfig(t), gated, tc.agent)
			if err == nil || !strings.Contains(err.Error(), tc.wantScorer) {
				t.Errorf("run: err = %v, want the gate to block on %q", err, tc.wantScorer)
			}
		})
	}
}
