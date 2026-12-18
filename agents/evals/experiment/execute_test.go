/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

// countingScorer records a fixed value and remembers how it was called.
type countingScorer struct {
	name string
	err  error
}

func (s *countingScorer) Name() string { return s.name }

func (s *countingScorer) Score(_ context.Context, tr experiment.TaskResult[*string, string]) (experiment.Score, error) {
	if s.err != nil {
		return experiment.Score{}, s.err
	}
	return experiment.Score{Name: s.name, Value: 1.0, Comment: "saw " + tr.Output}, nil
}

func makeCases(n int) []experiment.Case[*string, string] {
	cases := make([]experiment.Case[*string, string], 0, n)
	for i := range n {
		name := fmt.Sprintf("case-%02d", i)
		cases = append(cases, experiment.Case[*string, string]{Name: name, Input: &name})
	}
	return cases
}

func TestExecuteCasesPreservesOrderAndScores(t *testing.T) {
	cases := makeCases(8)
	opts := experiment.Opts[*string, string]{
		Cases:       cases,
		Concurrency: 4,
		Task: func(_ context.Context, input *string) (string, error) {
			return "out:" + *input, nil
		},
		Scorers: []experiment.Scorer[*string, string]{
			&countingScorer{name: "structural"},
			&countingScorer{name: "broken", err: errors.New("judge unavailable")},
		},
	}

	out := experiment.ExecuteCases(t.Context(), opts)
	if len(out) != len(cases) {
		t.Fatalf("outcomes: got = %d, want = %d", len(out), len(cases))
	}
	for i, sc := range out {
		if sc.Case.Name != cases[i].Name {
			t.Errorf("outcome %d: got case = %q, want = %q", i, sc.Case.Name, cases[i].Name)
		}
		if sc.TaskErr != nil {
			t.Errorf("case %q: unexpected task error %v", sc.Case.Name, sc.TaskErr)
		}
		if got, want := sc.Output, "out:"+cases[i].Name; got != want {
			t.Errorf("case %q: output got = %q, want = %q", sc.Case.Name, got, want)
		}
		if len(sc.Scores) != 2 {
			t.Fatalf("case %q: scores got = %d, want = 2", sc.Case.Name, len(sc.Scores))
		}
		if sc.Scores[0].Name != "structural" || sc.Scores[0].Value != 1.0 || sc.Scores[0].Err != nil {
			t.Errorf("case %q: structural score = %+v", sc.Case.Name, sc.Scores[0])
		}
		if sc.Scores[1].Name != "broken" || sc.Scores[1].Err == nil {
			t.Errorf("case %q: broken scorer entry = %+v, want recorded error", sc.Case.Name, sc.Scores[1])
		}
	}
}

func TestExecuteCasesTaskErrorRecorded(t *testing.T) {
	boom := errors.New("agent exploded")
	opts := experiment.Opts[*string, string]{
		Cases: makeCases(1),
		Task: func(_ context.Context, _ *string) (string, error) {
			return "", boom
		},
		Scorers: []experiment.Scorer[*string, string]{&countingScorer{name: "structural"}},
	}

	out := experiment.ExecuteCases(t.Context(), opts)
	if !errors.Is(out[0].TaskErr, boom) {
		t.Errorf("TaskErr: got = %v, want = %v", out[0].TaskErr, boom)
	}
	// Scorers still run against the zero-value output, as the sequential
	// runners always did.
	if len(out[0].Scores) != 1 || out[0].Scores[0].Err != nil {
		t.Errorf("scores after task error = %+v, want one successful entry", out[0].Scores)
	}
}

func TestExecuteCasesBoundsConcurrency(t *testing.T) {
	for _, tt := range []struct {
		name        string
		concurrency int
		wantMax     int64
	}{
		{name: "sequential by default", concurrency: 0, wantMax: 1},
		{name: "explicit sequential", concurrency: 1, wantMax: 1},
		{name: "bounded parallel", concurrency: 3, wantMax: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var inflight, highWater int64
			opts := experiment.Opts[*string, string]{
				Cases:       makeCases(9),
				Concurrency: tt.concurrency,
				Task: func(ctx context.Context, input *string) (string, error) {
					n := atomic.AddInt64(&inflight, 1)
					for {
						hw := atomic.LoadInt64(&highWater)
						if n <= hw || atomic.CompareAndSwapInt64(&highWater, hw, n) {
							break
						}
					}
					select {
					case <-ctx.Done():
					case <-time.After(10 * time.Millisecond):
					}
					atomic.AddInt64(&inflight, -1)
					return *input, nil
				},
			}

			experiment.ExecuteCases(t.Context(), opts)
			got := atomic.LoadInt64(&highWater)
			if got > tt.wantMax {
				t.Errorf("high-water in-flight: got = %d, want <= %d", got, tt.wantMax)
			}
			if tt.wantMax > 1 && got < 2 {
				t.Errorf("high-water in-flight: got = %d, want >= 2 (cases did not overlap)", got)
			}
		})
	}
}
