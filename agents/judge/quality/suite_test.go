/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package quality

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/judge"
)

// recordingJudge returns a fixed Judgement and records each request.
type recordingJudge struct {
	mu  sync.Mutex
	got []judge.Request
	out *judge.Judgement
}

func (j *recordingJudge) Judge(_ context.Context, r *judge.Request) (*judge.Judgement, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.got = append(j.got, *r)
	return j.out, nil
}

// The suite's cases follow judgeCases in order, each keyed by its own name,
// so a --short run keeps one case per judgment mode.
func TestNewCases(t *testing.T) {
	s := New(Config{ExperimentName: "judge-eval", Judge: &recordingJudge{}})
	want := judgeCases()
	if len(s.Cases) != len(want) {
		t.Fatalf("len(Cases): got = %d, want = %d", len(s.Cases), len(want))
	}
	for i, c := range s.Cases {
		if c.Name != want[i].name {
			t.Errorf("Cases[%d].Name: got = %q, want = %q", i, c.Name, want[i].name)
		}
		if c.Input == nil || *c.Input != want[i].name {
			t.Errorf("Cases[%d].Input: got = %v, want the case name %q", i, c.Input, want[i].name)
		}
		if got := c.Metadata["mode"]; got != string(want[i].req.Mode) {
			t.Errorf("Cases[%d].Metadata[mode]: got = %v, want = %q", i, got, want[i].req.Mode)
		}
	}
	if s.Store == nil {
		t.Error("Store: got = nil, want the trace store the scorers read")
	}
}

// The task sends the judge under test exactly the request of the case it
// runs, and returns the judge's Judgement.
func TestNewTaskSendsTheCaseRequest(t *testing.T) {
	out := &judge.Judgement{Score: 0.5, Reasoning: "reasoning"}
	j := &recordingJudge{out: out}
	s := New(Config{ExperimentName: "judge-eval", Judge: j})

	for _, c := range []int{0, len(s.Cases) - 1} {
		input := s.Cases[c].Input
		got, err := s.Task(t.Context(), input)
		if err != nil {
			t.Fatalf("Task(%q): %v", *input, err)
		}
		if got != out {
			t.Errorf("Task(%q): got = %+v, want the judge's Judgement", *input, got)
		}
	}
	want := []judge.Request{judgeCases()[0].req, judgeCases()[len(s.Cases)-1].req}
	if diff := cmp.Diff(want, j.got); diff != "" {
		t.Errorf("requests sent to the judge under test (-want, +got):\n%s", diff)
	}
}

// The meta-judge scorers are registered only with a meta-judge, so a lean
// run does not report them as zeros.
func TestNewScorerNames(t *testing.T) {
	for _, tc := range []struct {
		name      string
		metaJudge judge.Interface
		want      []string
	}{
		{name: "lean", want: metricNames},
		{name: "meta-judge", metaJudge: &recordingJudge{}, want: slices.Concat(metricNames, metaMetricNames)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{ExperimentName: "judge-eval", Judge: &recordingJudge{}, MetaJudge: tc.metaJudge})
			got := make([]string, 0, len(s.Scorers))
			for _, sc := range s.Scorers {
				got = append(got, sc.Name())
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("scorer names (-want, +got):\n%s", diff)
			}
		})
	}
}
