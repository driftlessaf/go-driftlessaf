/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment_test

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

func TestCallbackGradeRequirement(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		graded  bool
		noTrace bool
		emit    func(evals.Observer)
		want    float64
		wantErr bool
	}{
		{name: "structural silence", want: 1},
		{name: "judge silence", graded: true, wantErr: true},
		{name: "structural missing trace", noTrace: true},
		{name: "judge missing trace", graded: true, noTrace: true, wantErr: true},
		{name: "log is not a grade", graded: true, emit: func(o evals.Observer) { o.Log("judge unavailable") }, wantErr: true},
		{name: "measured zero", graded: true, emit: func(o evals.Observer) { o.Grade(0, "missed the issue") }},
		{name: "measured pass", graded: true, emit: func(o evals.Observer) { o.Grade(1, "caught the issue") }, want: 1},
		{name: "explicit failure", graded: true, emit: func(o evals.Observer) { o.Fail("invalid review") }},
		{name: "failure wins over grade", graded: true, emit: func(o evals.Observer) { o.Grade(1, "grade"); o.Fail("failure") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := &experiment.TraceStore[string]{}
			if !tt.noTrace {
				store.Store("case", &agenttrace.Trace[string]{Result: "review"})
			}
			constructor := experiment.FromCallback[string, string]
			if tt.graded {
				constructor = experiment.FromGradedCallback[string, string]
			}
			scorer := constructor("quality", func(o evals.Observer, _ *agenttrace.Trace[string]) {
				if tt.noTrace {
					t.Fatal("callback invoked without a trace")
				}
				if tt.emit != nil {
					tt.emit(o)
				}
			}, store)
			got, err := scorer.Score(t.Context(), experiment.TaskResult[string, string]{Input: "case"})
			if (err != nil) != tt.wantErr {
				t.Fatalf("Score() error = %v, want error %v", err, tt.wantErr)
			}
			if err == nil && got.Value != tt.want {
				t.Errorf("Score().Value = %v, want %v", got.Value, tt.want)
			}
		})
	}
}

func TestCallbackRejectsInvalidGrades(t *testing.T) {
	t.Parallel()
	for _, value := range []float64{-0.1, 11, math.NaN(), math.Inf(1), math.Inf(-1)} {
		for _, graded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/graded=%v", value, graded), func(t *testing.T) {
				t.Parallel()
				store := &experiment.TraceStore[string]{}
				store.Store("case", &agenttrace.Trace[string]{Result: "review"})
				constructor := experiment.FromCallback[string, string]
				if graded {
					constructor = experiment.FromGradedCallback[string, string]
				}
				scorer := constructor("quality", func(o evals.Observer, _ *agenttrace.Trace[string]) {
					o.Grade(value, "invalid measurement")
				}, store)
				if _, err := scorer.Score(t.Context(), experiment.TaskResult[string, string]{Input: "case"}); err == nil {
					t.Errorf("Score() accepted %v, want unmeasured error", value)
				}
			})
		}
	}
}

// A retried Task stores one trace per attempt. Scorers read the latest, and
// usage accounting reads all of them.
func TestTraceStoreKeepsEveryAttempt(t *testing.T) {
	t.Parallel()

	store := &experiment.TraceStore[string]{}
	first := &agenttrace.Trace[string]{Result: "first"}
	second := &agenttrace.Trace[string]{Result: "second"}
	store.Store("case", first)
	store.Store("case", second)

	if got := store.Load("case"); got != second {
		t.Errorf("Load: got = %v, want the latest trace", got)
	}
	if got, want := store.LoadAll("case"), []*agenttrace.Trace[string]{first, second}; !slices.Equal(got, want) {
		t.Errorf("LoadAll: got = %v, want = %v", got, want)
	}
	if got := store.Load("missing"); got != nil {
		t.Errorf("Load(missing): got = %v, want nil", got)
	}
	if got := store.LoadAll("missing"); got != nil {
		t.Errorf("LoadAll(missing): got = %v, want nil", got)
	}
}
