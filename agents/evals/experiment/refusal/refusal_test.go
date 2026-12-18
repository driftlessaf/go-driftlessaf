/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package refusal_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/refusal"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
)

func TestNoRefusal(t *testing.T) {
	t.Parallel()

	cyber := &claudeexecutor.RefusalError{Category: "cyber", Explanation: "matched a cyber policy pattern"}
	bio := &claudeexecutor.RefusalError{Category: "bio", Explanation: "matched a bio policy pattern"}
	const cyberComment = "refusal category=cyber: matched a cyber policy pattern"
	other := errors.New("no content in Claude's response")

	for _, tt := range []struct {
		name        string
		nilStore    bool
		traceErrors []error
		taskErr     error
		want        float64
		wantComment string
	}{
		{name: "no trace and no task error", want: 1},
		{name: "completed trace", traceErrors: []error{nil}, want: 1},
		{name: "other error", traceErrors: []error{other}, taskErr: other, want: 1},
		{name: "refused trace", traceErrors: []error{cyber}, taskErr: cyber, wantComment: cyberComment},
		{name: "wrapped refusal", traceErrors: []error{fmt.Errorf("executing agent: %w", cyber)}, wantComment: cyberComment},
		{name: "refused attempt before a retry that succeeded", traceErrors: []error{cyber, nil}, wantComment: cyberComment},
		{name: "every refused attempt is listed", traceErrors: []error{cyber, bio}, taskErr: bio, wantComment: "refusal category=cyber,bio: matched a bio policy pattern"},
		{name: "no category or explanation", traceErrors: []error{&claudeexecutor.RefusalError{}}, wantComment: "refusal category=unspecified"},
		{name: "task error without a trace", taskErr: fmt.Errorf("running case: %w", cyber), wantComment: cyberComment},
		{name: "task error without a store", nilStore: true, taskErr: cyber, wantComment: cyberComment},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			store := &experiment.TraceStore[string]{}
			for _, err := range tt.traceErrors {
				store.Store("case", &agenttrace.Trace[string]{Error: err})
			}
			if tt.nilStore {
				store = nil
			}

			scorer := refusal.NoRefusal[string, string](store)
			got, err := scorer.Score(t.Context(), experiment.TaskResult[string, string]{Input: "case", Err: tt.taskErr})
			if err != nil {
				t.Fatalf("Score: %v", err)
			}
			want := experiment.Score{Name: refusal.NoRefusalName, Value: tt.want, Comment: tt.wantComment}
			if got != want || scorer.Name() != refusal.NoRefusalName {
				t.Errorf("Score: got = %+v from %q, want = %+v", got, scorer.Name(), want)
			}
		})
	}
}

// ExecuteCases hands each scorer the Task's error, so a refusal is counted
// even when the Task records no trace.
func TestExecuteCasesPassesTaskErrorToScorers(t *testing.T) {
	t.Parallel()

	out := experiment.ExecuteCases(t.Context(), experiment.Opts[string, string]{
		Cases: []experiment.Case[string, string]{{Name: "refused", Input: "refused"}, {Name: "answered", Input: "answered"}},
		Task: func(_ context.Context, input string) (string, error) {
			if input == "refused" {
				return "", &claudeexecutor.RefusalError{Category: "cyber"}
			}
			return "answer", nil
		},
		Scorers: []experiment.Scorer[string, string]{refusal.NoRefusal[string, string](nil)},
	})

	for i, want := range []float64{0, 1} {
		if got := out[i].Scores[0].Value; got != want {
			t.Errorf("case %q: got = %v, want = %v", out[i].Case.Name, got, want)
		}
	}
}
