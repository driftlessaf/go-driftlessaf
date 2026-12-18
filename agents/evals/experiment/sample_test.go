/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

// scriptScorer replays one scripted sample per Score call and counts the calls.
// A step with err set stands for a judge call that failed. Score returns an
// error once the script runs out, so an extra call fails the test instead of
// passing silently.
type scriptScorer struct {
	name  string
	steps []scriptStep
	calls int
}

// scriptStep is one sample: a value with an optional comment, or an error.
type scriptStep struct {
	value   float64
	comment string
	err     error
}

var _ experiment.Scorer[*string, string] = (*scriptScorer)(nil)

func (s *scriptScorer) Name() string { return s.name }

func (s *scriptScorer) Score(_ context.Context, _ experiment.TaskResult[*string, string]) (experiment.Score, error) {
	s.calls++
	if s.calls > len(s.steps) {
		return experiment.Score{}, fmt.Errorf("scorer %q: call %d is past the %d scripted samples", s.name, s.calls, len(s.steps))
	}
	step := s.steps[s.calls-1]
	if step.err != nil {
		return experiment.Score{}, step.err
	}
	return experiment.Score{Name: s.name, Value: step.value, Comment: step.comment}, nil
}

// scriptOf builds one successful step per value.
func scriptOf(values ...float64) []scriptStep {
	steps := make([]scriptStep, 0, len(values))
	for _, v := range values {
		steps = append(steps, scriptStep{value: v})
	}
	return steps
}

func TestMedianSelectsMedianSample(t *testing.T) {
	boom := errors.New("judge unavailable")
	for _, tt := range []struct {
		name      string
		samples   int
		steps     []scriptStep
		wantValue float64
		// wantCount is the surviving sample count the comment must record.
		wantCount int
	}{
		{
			name:      "invalid samples cannot become the median",
			samples:   7,
			steps:     scriptOf(11, math.NaN(), math.Inf(1), -0.1, math.Inf(-1), 0.25, 0.5),
			wantValue: 0.5,
			wantCount: 2,
		},
		{
			name:      "one low outlier does not pull the median down",
			samples:   5,
			steps:     scriptOf(1, 1, 0.05, 1, 1),
			wantValue: 1,
			wantCount: 5,
		},
		{
			name:      "every sample low returns a low median",
			samples:   5,
			steps:     scriptOf(0, 0.1, 0, 0.05, 0),
			wantValue: 0,
			wantCount: 5,
		},
		{
			name:      "an even sample count takes the upper median",
			samples:   4,
			steps:     scriptOf(0, 0.2, 0.8, 1),
			wantValue: 0.8,
			wantCount: 4,
		},
		{
			name:      "an errored sample is dropped from the median",
			samples:   5,
			steps:     []scriptStep{{value: 0.9}, {err: boom}, {value: 0.1}, {value: 0.9}, {value: 0.9}},
			wantValue: 0.9,
			wantCount: 4,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inner := &scriptScorer{name: "judge", steps: tt.steps}

			got, err := experiment.Median(tt.samples, inner).
				Score(t.Context(), experiment.TaskResult[*string, string]{})
			if err != nil {
				t.Fatalf("Score: unexpected error %v", err)
			}
			if got.Value != tt.wantValue {
				t.Errorf("median value: got = %v, want = %v", got.Value, tt.wantValue)
			}
			if got.Name != inner.Name() {
				t.Errorf("score name: got = %q, want = %q", got.Name, inner.Name())
			}
			if want := fmt.Sprintf("of %d samples", tt.wantCount); !strings.Contains(got.Comment, want) {
				t.Errorf("comment: got = %q, want it to contain %q", got.Comment, want)
			}
			if inner.calls != tt.samples {
				t.Errorf("inner Score calls: got = %d, want = %d", inner.calls, tt.samples)
			}
		})
	}
}

func TestMedianEverySampleInvalidReturnsError(t *testing.T) {
	inner := &scriptScorer{name: "judge", steps: scriptOf(11, math.NaN(), math.Inf(1))}
	if _, err := experiment.Median(3, inner).Score(t.Context(), experiment.TaskResult[*string, string]{}); err == nil {
		t.Fatal("Score accepted only invalid samples, want error")
	}
}

func TestMedianOneSampleOrFewerReturnsInner(t *testing.T) {
	for _, tt := range []struct {
		name    string
		samples int
	}{
		{name: "one sample", samples: 1},
		{name: "zero samples", samples: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inner := &scriptScorer{name: "judge", steps: scriptOf(0.42)}

			got := experiment.Median(tt.samples, inner)
			if got != experiment.Scorer[*string, string](inner) {
				t.Fatalf("Median(%d, inner): got a decorator, want inner unchanged", tt.samples)
			}
			score, err := got.Score(t.Context(), experiment.TaskResult[*string, string]{})
			if err != nil {
				t.Fatalf("Score: unexpected error %v", err)
			}
			if score.Value != 0.42 {
				t.Errorf("score value: got = %v, want = %v", score.Value, 0.42)
			}
			if inner.calls != 1 {
				t.Errorf("inner Score calls: got = %d, want = 1", inner.calls)
			}
		})
	}
}

func TestMedianEverySampleErroredReturnsError(t *testing.T) {
	boom := errors.New("judge unavailable")
	inner := &scriptScorer{name: "judge", steps: []scriptStep{{err: boom}, {err: boom}, {err: boom}}}

	got, err := experiment.Median(3, inner).
		Score(t.Context(), experiment.TaskResult[*string, string]{})
	if !errors.Is(err, boom) {
		t.Fatalf("Score error: got = %v, want = %v", err, boom)
	}
	if got.Name != inner.Name() || got.Value != 0 {
		t.Errorf("score: got = %+v, want name = %q and value = 0", got, inner.Name())
	}
	if inner.calls != 3 {
		t.Errorf("inner Score calls: got = %d, want = 3", inner.calls)
	}
}

func TestMedianCommentRecordsEverySample(t *testing.T) {
	inner := &scriptScorer{name: "judge", steps: []scriptStep{
		{value: 0.25, comment: "one hunk missing"},
		{value: 0.5, comment: "two hunks missing"},
		{value: 0.75, comment: "three hunks missing"},
	}}

	got, err := experiment.Median(3, inner).
		Score(t.Context(), experiment.TaskResult[*string, string]{})
	if err != nil {
		t.Fatalf("Score: unexpected error %v", err)
	}
	// The sample list carries every value, and the selected sample keeps its
	// own comment.
	for _, want := range []string{"[0.25 0.5 0.75]", "3 samples", "two hunks missing"} {
		if !strings.Contains(got.Comment, want) {
			t.Errorf("comment: got = %q, want it to contain %q", got.Comment, want)
		}
	}
}

func TestMedianNameIsInnerName(t *testing.T) {
	inner := &scriptScorer{name: "fix-completeness", steps: scriptOf(1, 1)}

	if got := experiment.Median(5, inner).Name(); got != inner.Name() {
		t.Errorf("Name: got = %q, want = %q", got, inner.Name())
	}
}

func TestMedianWithAgreementScoresAgreement(t *testing.T) {
	boom := errors.New("judge unavailable")
	for _, tt := range []struct {
		name          string
		samples       int
		steps         []scriptStep
		wantMedian    float64
		wantAgreement float64
		// wantComment is a fragment the agreement comment must contain.
		wantComment string
	}{
		{
			name:          "every sample agrees",
			samples:       5,
			steps:         scriptOf(0.9, 0.9, 0.9, 0.9, 0.9),
			wantMedian:    0.9,
			wantAgreement: 1,
			wantComment:   "5 of 5 samples within 0.1 of median 0.9",
		},
		{
			name:          "one outlier lowers agreement but not the median",
			samples:       5,
			steps:         scriptOf(0.2, 0.75, 0.8, 0.85, 0.9),
			wantMedian:    0.8,
			wantAgreement: 0.8,
			wantComment:   "4 of 5 samples",
		},
		{
			name:          "a sample exactly one tolerance away agrees",
			samples:       3,
			steps:         scriptOf(0.7, 0.8, 0.9),
			wantMedian:    0.8,
			wantAgreement: 1,
			wantComment:   "3 of 3 samples",
		},
		{
			name:          "a split judge scores low agreement",
			samples:       5,
			steps:         scriptOf(0, 0, 1, 1, 1),
			wantMedian:    1,
			wantAgreement: 0.6,
			wantComment:   "3 of 5 samples",
		},
		{
			name:          "an errored sample leaves the denominator",
			samples:       5,
			steps:         []scriptStep{{value: 0.9}, {err: boom}, {value: 0.1}, {value: 0.9}, {value: 0.9}},
			wantMedian:    0.9,
			wantAgreement: 0.75,
			wantComment:   "3 of 4 samples",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inner := &scriptScorer{name: "judge", steps: tt.steps}
			median, agreement := experiment.MedianWithAgreement(tt.samples, inner)
			r := experiment.TaskResult[*string, string]{Input: new("case")}

			gotMedian, err := median.Score(t.Context(), r)
			if err != nil {
				t.Fatalf("median Score: unexpected error %v", err)
			}
			gotAgreement, err := agreement.Score(t.Context(), r)
			if err != nil {
				t.Fatalf("agreement Score: unexpected error %v", err)
			}

			if gotMedian.Value != tt.wantMedian {
				t.Errorf("median value: got = %v, want = %v", gotMedian.Value, tt.wantMedian)
			}
			if gotAgreement.Value != tt.wantAgreement {
				t.Errorf("agreement value: got = %v, want = %v", gotAgreement.Value, tt.wantAgreement)
			}
			if want := "judge-agreement"; gotAgreement.Name != want || agreement.Name() != want {
				t.Errorf("agreement name: got = %q (scorer %q), want = %q", gotAgreement.Name, agreement.Name(), want)
			}
			if !strings.Contains(gotAgreement.Comment, tt.wantComment) {
				t.Errorf("agreement comment: got = %q, want it to contain %q", gotAgreement.Comment, tt.wantComment)
			}
			// The agreement reuses the median's samples: no extra judge call.
			if inner.calls != tt.samples {
				t.Errorf("inner Score calls: got = %d, want = %d", inner.calls, tt.samples)
			}
		})
	}
}

func TestMedianWithAgreementErrors(t *testing.T) {
	boom := errors.New("judge unavailable")
	for _, tt := range []struct {
		name string
		// scoreMedian runs the median scorer for the case before the agreement
		// scorer.
		scoreMedian bool
		steps       []scriptStep
		wantErr     string
	}{
		{
			name:        "agreement listed before its median",
			scoreMedian: false,
			steps:       scriptOf(0.9, 0.9, 0.9),
			wantErr:     "list the agreement scorer after its median scorer",
		},
		{
			name:        "every sample errored",
			scoreMedian: true,
			steps:       []scriptStep{{err: boom}, {err: boom}, {err: boom}},
			wantErr:     "no usable sample",
		},
		{
			name:        "every sample out of range",
			scoreMedian: true,
			steps:       scriptOf(11, math.NaN(), math.Inf(1)),
			wantErr:     "no usable sample",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inner := &scriptScorer{name: "judge", steps: tt.steps}
			median, agreement := experiment.MedianWithAgreement(3, inner)
			r := experiment.TaskResult[*string, string]{Input: new("case")}

			if tt.scoreMedian {
				_, _ = median.Score(t.Context(), r)
			}
			_, err := agreement.Score(t.Context(), r)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("agreement Score error: got = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestMedianWithAgreementReadsSamplesOnce(t *testing.T) {
	inner := &scriptScorer{name: "judge", steps: scriptOf(0.9, 0.9, 0.9)}
	median, agreement := experiment.MedianWithAgreement(3, inner)
	r := experiment.TaskResult[*string, string]{Input: new("case")}

	if _, err := median.Score(t.Context(), r); err != nil {
		t.Fatalf("median Score: unexpected error %v", err)
	}
	if _, err := agreement.Score(t.Context(), r); err != nil {
		t.Fatalf("first agreement Score: unexpected error %v", err)
	}
	// A second read without a new median sample has nothing to report, so a
	// stale agreement never passes for a fresh one.
	if _, err := agreement.Score(t.Context(), r); err == nil {
		t.Error("second agreement Score: got nil error, want error for samples already read")
	}
}

func TestMedianWithAgreementOneSampleOrFewer(t *testing.T) {
	for _, tt := range []struct {
		name    string
		samples int
	}{
		{name: "one sample", samples: 1},
		{name: "zero samples", samples: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inner := &scriptScorer{name: "judge", steps: scriptOf(0.42)}

			median, agreement := experiment.MedianWithAgreement(tt.samples, inner)
			if median != experiment.Scorer[*string, string](inner) {
				t.Errorf("median: got a decorator, want inner unchanged")
			}
			if agreement != nil {
				t.Errorf("agreement: got %v, want nil", agreement)
			}
		})
	}
}

// caseValueScorer scores every case with the value its input names, so a
// concurrent run has a known agreement for each case. It is safe for
// concurrent use.
type caseValueScorer struct {
	mu     sync.Mutex
	values map[string][]float64
	calls  map[string]int
}

func (s *caseValueScorer) Name() string { return "judge" }

func (s *caseValueScorer) Score(_ context.Context, r experiment.TaskResult[*string, string]) (experiment.Score, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	values := s.values[*r.Input]
	i := s.calls[*r.Input]
	s.calls[*r.Input]++
	if i >= len(values) {
		return experiment.Score{}, fmt.Errorf("case %q: call %d is past the %d scripted samples", *r.Input, i+1, len(values))
	}
	return experiment.Score{Name: "judge", Value: values[i]}, nil
}

func TestMedianWithAgreementConcurrentCases(t *testing.T) {
	// Each case's agreement differs, so a sample recorded under the wrong case
	// shows up as a wrong value.
	want := map[string]float64{"agree": 1, "split": 0.6, "outlier": 0.8}
	inner := &caseValueScorer{
		values: map[string][]float64{
			"agree":   {0.9, 0.9, 0.9, 0.9, 0.9},
			"split":   {0, 0, 1, 1, 1},
			"outlier": {0.2, 0.75, 0.8, 0.85, 0.9},
		},
		calls: map[string]int{},
	}
	median, agreement := experiment.MedianWithAgreement[*string, string](5, inner)

	cases := make([]experiment.Case[*string, string], 0, len(want))
	for name := range want {
		cases = append(cases, experiment.Case[*string, string]{Name: name, Input: new(name)})
	}
	scored := experiment.ExecuteCases(t.Context(), experiment.Opts[*string, string]{
		Cases:       cases,
		Task:        func(context.Context, *string) (string, error) { return "", nil },
		Scorers:     []experiment.Scorer[*string, string]{median, agreement},
		Concurrency: len(cases),
	})

	for _, sc := range scored {
		if len(sc.Scores) != 2 {
			t.Fatalf("case %q: got %d scores, want 2", sc.Case.Name, len(sc.Scores))
		}
		got := sc.Scores[1]
		if got.Err != nil {
			t.Errorf("case %q agreement: unexpected error %v", sc.Case.Name, got.Err)
			continue
		}
		if got.Value != want[sc.Case.Name] {
			t.Errorf("case %q agreement: got = %v, want = %v", sc.Case.Name, got.Value, want[sc.Case.Name])
		}
	}
}
